// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package alertepisodes

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-kusto-go/azkustodata/kql"
	"github.com/Azure/azure-kusto-go/azkustodata/query"
	v2 "github.com/Azure/azure-kusto-go/azkustodata/query/v2"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// Include resolutions before filtering by namespace or resource ID: a resolution can carry
// no region, namespace or resource_id label. The table's retention policy bounds the input.
const alertEpisodesQuery = `alertEvents
| where targetResourceId =~ workspace
| where region =~ targetRegion or (isempty(region) and monitorCondition =~ "Resolved")
| where isnotempty(alertId) and monitorCondition in~ ("Fired", "Resolved")
| extend labels = alertContext.labels
| extend ns = tostring(labels.namespace), owner = tolower(tostring(labels.resource_id)), name = coalesce(tostring(labels.alertname), tostring(split(alertRule, "/")[-1])),
         groupName = coalesce(tostring(split(tostring(alertContext.ruleGroup), "/")[-1]), tostring(split(alertRule, "/")[0]))
| extend attributable = isnotempty(ns) or isnotempty(owner), eligible = monitoringService =~ "Prometheus" and groupName == "kubernetes-apps"
         and name in ("KubeDeploymentReplicasMismatch", "KubeContainerWaiting", "KubePodNotReady", "KubePodCrashLooping", "KubeDeploymentRolloutStuck")
| summarize resolutions = countif(monitorCondition =~ "Resolved"), ResolvedAt = maxif(resolvedDateTime, monitorCondition =~ "Resolved"),
            FiredAt = min(firedDateTime), namespaces = make_set_if(ns, isnotempty(ns) and region =~ targetRegion, 2),
            owners = make_set_if(owner, isnotempty(owner) and region =~ targetRegion, 2),
            names = make_set_if(name, attributable and isnotempty(name), 2),
            holds = make_set_if(tostring(alertContext["for"]), isnotempty(tostring(alertContext["for"])), 2),
            eligibleRows = countif(eligible and attributable), ineligibleRows = countif(attributable and monitorCondition =~ "Fired" and not(eligible)),
            guestRows = countif(isnotempty(tostring(labels.hostedcontrolplane)))
            by ID = tolower(alertId)
| where array_length(namespaces) <= 1 and array_length(owners) <= 1 and array_length(namespaces) + array_length(owners) > 0
| where array_length(names) == 1
| extend Eligible = eligibleRows > 0 and ineligibleRows == 0 and guestRows == 0
// A live reporting window, its upgrade attempt and its baseline can each span one day.
| where resolutions == 0 or (Eligible and ResolvedAt > ago(3d) and ResolvedAt > FiredAt)
| project ID, Namespace = tostring(namespaces[0]), AlertName = tostring(names[0]), Owner = tostring(owners[0]), FiredAt,
          ResolvedAt, Eligible, Hold = iff(array_length(holds) == 1, tostring(holds[0]), "")`

type episode struct {
	coreapi.FiringAlert
	// owner is the lower-case resource ID of the HCP that the alert names, if it names one.
	owner           string
	resolvedAt      time.Time
	upgradeEligible bool
	activation      time.Time
}

// Azure Monitor expresses the Prometheus pending duration as an ISO 8601 time duration.
var pendingDuration = regexp.MustCompile(`^PT([0-9]+H)?([0-9]+M)?([0-9]+(\.[0-9]+)?S)?$`)

func activationTime(fired time.Time, hold string) time.Time {
	if len(hold) <= 2 || !pendingDuration.MatchString(hold) {
		return time.Time{}
	}
	duration, err := time.ParseDuration(strings.ToLower(hold[2:]))
	if err != nil {
		return time.Time{}
	}
	return fired.Add(-duration)
}

// snapshot is one complete regional observation of alert episodes.
type snapshot struct {
	refreshedAt time.Time
	// byNamespace holds the episodes that carry a namespace.
	byNamespace map[string][]episode
	// byOwner holds the episodes that name an HCP and carry no namespace.
	byOwner map[string][]episode
}

// episodesOf returns the episodes of one HCP. An episode that names an HCP belongs to that HCP,
// and a namespace it carries has to be one of that HCP's. An episode that names none belongs to
// the HCP of its namespace.
func (s *snapshot) episodesOf(spc *coreapi.ServiceProviderCluster) []episode {
	hcp := strings.ToLower(spc.ResourceID.Parent.String())
	episodes := slices.Clone(s.byOwner[hcp])
	for _, ns := range []string{spc.Status.ControlPlaneNamespace, spc.Status.HostedClusterNamespace} {
		for _, e := range s.byNamespace[ns] {
			if len(e.owner) == 0 || e.owner == hcp {
				episodes = append(episodes, e)
			}
		}
	}
	return episodes
}

const HCPAlertEpisodesCachedReaderControllerName = "HCPAlertEpisodesCachedReader"

const refreshInterval = 5 * time.Minute

// A refresh has to finish before the next one is due.
const refreshTimeout = 4 * time.Minute

// CachedReader holds the current and recently resolved alert episodes for one regional HCP workspace.
// It refreshes on its own schedule. Its readers poll it and never drive it.
type CachedReader struct {
	client    *azkustodata.Client
	database  string
	region    string
	workspace string

	episodes    atomic.Pointer[snapshot]
	lastRefresh prometheus.Gauge
}

func NewCachedReader(client *azkustodata.Client, database, region, workspace string, registerer prometheus.Registerer) *CachedReader {
	lastRefresh := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "backend_hcp_alerts_last_refresh_time_seconds",
		Help: "Unix time of the last successful refresh of HCP alert episodes from Kusto.",
	})
	registerer.MustRegister(lastRefresh)
	return &CachedReader{client: client, database: database, region: region, workspace: workspace, lastRefresh: lastRefresh}
}

// HasSynced reports whether a complete snapshot is available.
func (c *CachedReader) HasSynced() bool {
	return c.episodes.Load() != nil
}

func (c *CachedReader) Run(ctx context.Context, _ int) {
	defer utilruntime.HandleCrash()
	ctx = utils.ContextWithControllerName(ctx, HCPAlertEpisodesCachedReaderControllerName)
	ctx = utils.ContextWithLogger(ctx, utils.LoggerFromContext(ctx).WithValues(utils.LogValues{}.AddControllerName(HCPAlertEpisodesCachedReaderControllerName)...))
	wait.JitterUntilWithContext(ctx, func(ctx context.Context) {
		if err := c.refresh(ctx); err != nil {
			utils.LoggerFromContext(ctx).Error(err, "Failed to refresh HCP alert episodes")
			return
		}
		c.lastRefresh.SetToCurrentTime()
	}, refreshInterval, 0.1, true)
}

func (c *CachedReader) refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	params := kql.NewParameters().AddString("targetRegion", c.region).AddString("workspace", c.workspace)
	data, err := c.client.Query(ctx, c.database, kql.New(alertEpisodesQuery), azkustodata.QueryParameters(params))
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	refreshedAt := time.Now()

	// A response interrupted after its primary table can contain usable rows
	// without confirming that the regional observation completed.
	for _, table := range data.Tables() {
		if table.Kind() != v2.QueryCompletionInformationKind {
			continue
		}
		for _, row := range table.Rows() {
			event, err := row.StringByName("EventTypeName")
			if err != nil {
				return err
			}
			if event != "QueryInfo" {
				continue
			}
			code, err := row.IntByName("StatusCode")
			if err != nil {
				return err
			}
			if code == nil || *code != 0 {
				return fmt.Errorf("alert episode query did not complete successfully")
			}
			rows, err := query.ToStructs[alertEpisodeRow](data)
			if err != nil {
				return err
			}
			c.replace(ctx, rows, refreshedAt)
			return nil
		}
	}
	return fmt.Errorf("alert episode query returned no completion information")
}

// alertEpisodeRow is one row of the alert episodes query.
type alertEpisodeRow struct {
	ID, Namespace, AlertName, Owner string
	FiredAt, ResolvedAt             time.Time
	Eligible                        bool
	Hold                            string
}

// An episode that cannot be used is skipped so that it cannot block the regional observation.
func (c *CachedReader) replace(ctx context.Context, rows []alertEpisodeRow, refreshedAt time.Time) {
	logger := utils.LoggerFromContext(ctx)
	byNamespace, byOwner := map[string][]episode{}, map[string][]episode{}
	for _, row := range rows {
		id, err := azcorearm.ParseResourceID(row.ID)
		if err != nil {
			logger.Error(err, "Skipping alert episode with an invalid alert resource ID", "alertID", row.ID)
			continue
		}
		owner := strings.ToLower(row.Owner)
		if (len(row.Namespace) == 0 && len(owner) == 0) || len(row.AlertName) == 0 || row.FiredAt.IsZero() {
			logger.Error(nil, "Skipping incomplete alert episode", "alertID", row.ID)
			continue
		}
		e := episode{
			FiringAlert:     coreapi.FiringAlert{AlertResourceID: id, AlertName: row.AlertName, FiredAt: metav1.NewTime(row.FiredAt.UTC())},
			owner:           owner,
			resolvedAt:      row.ResolvedAt,
			upgradeEligible: row.Eligible,
			activation:      activationTime(row.FiredAt, row.Hold),
		}
		if len(row.Namespace) == 0 {
			byOwner[owner] = append(byOwner[owner], e)
		} else {
			byNamespace[row.Namespace] = append(byNamespace[row.Namespace], e)
		}
	}
	c.episodes.Store(&snapshot{refreshedAt: refreshedAt, byNamespace: byNamespace, byOwner: byOwner})
}
