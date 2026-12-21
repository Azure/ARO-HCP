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
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-kusto-go/azkustodata/kql"
	"github.com/Azure/azure-kusto-go/azkustodata/query"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// The query pairs the firing of each alert with its resolution and leaves out alerts that
// resolved before resolvedSince. It returns the labels of an alert unread: CachedReader.replace
// takes the HCP and the workload of the alert from them. The labels come from a firing, because
// a resolution can carry none. Azure sends no pending time for a rule that has none, which the
// query returns as PT0S. The table's retention policy bounds the input.
const alertEpisodesQuery = `alertEvents
| where targetResourceId =~ workspace
| where monitoringService =~ "Prometheus"
| where isnotempty(alertId) and monitorCondition in~ ("Fired", "Resolved")
| summarize resolutions = countif(monitorCondition =~ "Resolved"), ResolvedAt = maxif(resolvedDateTime, monitorCondition =~ "Resolved"),
            FiredAt = min(firedDateTime), Labels = take_anyif(alertContext.labels, monitorCondition =~ "Fired"),
            pendingDurations = make_set_if(tostring(alertContext["for"]), isnotempty(tostring(alertContext["for"])), 2)
            by ID = tolower(alertId)
| where resolutions == 0 or (ResolvedAt > resolvedSince and ResolvedAt > FiredAt)
| project FiredAt, ResolvedAt, Labels = tostring(Labels),
          PendingDuration = case(array_length(pendingDurations) == 0, "PT0S",
                                 array_length(pendingDurations) == 1, tostring(pendingDurations[0]), "")`

// resolvedEpisodeRetention is how long a resolved alert stays in the snapshot. An upgrade is
// reported on for the reporting window, and looks back from its start for rules that already
// fired.
const resolvedEpisodeRetention = reportingWindow + alreadyFiringLookback

// episode is one firing of an alert, from pending to resolved.
type episode struct {
	// alertName is the name of the alert rule.
	alertName string

	// hcpResourceID is the lower-case resource ID of the HCP that the alert names, if it names one.
	hcpResourceID string

	// workload is the Deployment, StatefulSet, DaemonSet or Job that the alert is about, if it
	// names one or a pod of one.
	workload string

	// pendingSince is when the alert became pending. It is zero when the pending duration is unknown.
	pendingSince time.Time

	// firedAt is when the alert started firing.
	firedAt time.Time

	// resolvedAt is zero while the alert is firing.
	resolvedAt time.Time
}

// Azure Monitor expresses the Prometheus pending duration as an ISO 8601 time duration.
var isoTimeDuration = regexp.MustCompile(`^PT([0-9]+H)?([0-9]+M)?([0-9]+(\.[0-9]+)?S)?$`)

// pendingSince returns when an alert became pending, or the zero time for an unknown pending duration.
func pendingSince(fired time.Time, pendingDuration string) time.Time {
	if len(pendingDuration) <= 2 || !isoTimeDuration.MatchString(pendingDuration) {
		return time.Time{}
	}
	duration, err := time.ParseDuration(strings.ToLower(pendingDuration[2:]))
	if err != nil {
		return time.Time{}
	}
	return fired.Add(-duration)
}

// Kubernetes appends these suffixes to the pod names of a Deployment, of a StatefulSet, and
// of a DaemonSet or Job. A ReplicaSet hash only uses ten characters of the suffix alphabet. A
// shorter segment than five characters is taken for a part of the name, not for a hash.
var podNameSuffix = regexp.MustCompile(`(-[4-9bcdf]{5,10}-[bcdfghjklmnpqrstvwxz2456789]{5}|-[0-9]+|-[bcdfghjklmnpqrstvwxz2456789]{5})$`)

// workload returns the name of the Deployment, StatefulSet, DaemonSet or Job that an alert is
// about. The alert names it in a label, or names one of its pods. The result is empty when the
// alert does neither.
func workload(labels map[string]string) string {
	for _, controller := range []string{"deployment", "statefulset", "daemonset", "job_name"} {
		if name := labels[controller]; len(name) > 0 {
			return name
		}
	}
	return podNameSuffix.ReplaceAllString(labels["pod"], "")
}

// snapshot is one complete regional observation of alert episodes.
type snapshot struct {
	// refreshedAt is when the query that produced the snapshot started.
	refreshedAt time.Time

	// byNamespace holds the episodes that carry a namespace.
	byNamespace map[string][]episode

	// byHCPResourceID holds the episodes that name an HCP and carry no namespace.
	byHCPResourceID map[string][]episode
}

// episodesOf returns the episodes of one HCP. An episode that names an HCP belongs to that HCP,
// and a namespace it carries has to be one of that HCP's. An episode that names none belongs to
// the HCP of its namespace.
func (s *snapshot) episodesOf(spc *coreapi.ServiceProviderCluster) []episode {
	hcp := strings.ToLower(spc.ResourceID.Parent.String())
	episodes := slices.Clone(s.byHCPResourceID[hcp])
	for _, ns := range []string{spc.Status.ControlPlaneNamespace, spc.Status.HostedClusterNamespace} {
		for _, e := range s.byNamespace[ns] {
			if len(e.hcpResourceID) == 0 || e.hcpResourceID == hcp {
				episodes = append(episodes, e)
			}
		}
	}
	return episodes
}

const HCPAlertEpisodesCachedReaderControllerName = "HCPAlertEpisodesCachedReader"

// RefreshInterval is how often the reader takes a new snapshot. Its readers resync at the same
// pace, so a change reaches them within two intervals.
const RefreshInterval = time.Minute

// monitoringEventsDatabase matches kusto.monitoringEventsDatabase in config/config.yaml.
const monitoringEventsDatabase = "MonitoringEvents"

// refreshTimeout ends a query that hangs. In historical data the query took half a second for
// the busiest workspace and 4 seconds for all workspaces together.
const refreshTimeout = 30 * time.Second

// CachedReader holds the firing and recently resolved episodes of the alerts that
// post-upgrade findings are built from, for one regional HCP workspace.
// It refreshes on its own schedule. Its readers poll it and never drive it.
type CachedReader struct {
	client    *azkustodata.Client
	workspace string
	clock     utilsclock.PassiveClock

	episodes    atomic.Pointer[snapshot]
	lastRefresh prometheus.Gauge
}

// NewCachedReader returns a reader for the alerts of one HCP workspace.
//
//   - client queries the Kusto cluster that holds the alert events.
//   - workspace is the resource ID of the regional HCP Azure Monitor workspace.
//   - clock stamps each snapshot.
//   - registerer receives the gauge with the time of the last successful refresh.
func NewCachedReader(client *azkustodata.Client, workspace string, clock utilsclock.PassiveClock, registerer prometheus.Registerer) *CachedReader {
	lastRefresh := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "backend_hcp_alerts_last_refresh_time_seconds",
		Help: "Unix time of the last successful refresh of HCP alert episodes from Kusto.",
	})
	registerer.MustRegister(lastRefresh)
	return &CachedReader{client: client, workspace: workspace, clock: clock, lastRefresh: lastRefresh}
}

// HasSynced reports whether a complete snapshot is available.
func (c *CachedReader) HasSynced() bool {
	return c.episodes.Load() != nil
}

// Run refreshes the snapshot every RefreshInterval until ctx ends. A failed refresh keeps the
// previous snapshot. There is one loop, so the number of workers is not used.
func (c *CachedReader) Run(ctx context.Context, _ int) {
	defer utilruntime.HandleCrash()
	ctx = utils.ContextWithControllerName(ctx, HCPAlertEpisodesCachedReaderControllerName)
	ctx = utils.ContextWithLogger(ctx, utils.LoggerFromContext(ctx).WithValues(utils.LogValues{}.AddControllerName(HCPAlertEpisodesCachedReaderControllerName)...))
	wait.JitterUntilWithContext(ctx, func(ctx context.Context) {
		if err := c.refresh(ctx); err != nil {
			utils.LoggerFromContext(ctx).Error(err, "Failed to refresh HCP alert episodes")
			return
		}
		c.lastRefresh.Set(float64(c.clock.Now().Unix()))
	}, RefreshInterval, 0.1, true)
}

// refresh queries Kusto for the alerts of the workspace and replaces the snapshot with the
// result. On an error the previous snapshot stays.
func (c *CachedReader) refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	// The result holds what Kusto had when the query started.
	refreshedAt := c.clock.Now()
	// The cut-off is counted from the snapshot time, which is also what the reporting windows
	// are judged against, and not from the clock of Kusto.
	params := kql.NewParameters().AddString("workspace", c.workspace).AddDateTime("resolvedSince", refreshedAt.Add(-resolvedEpisodeRetention))
	data, err := completeQuery(ctx, c.client, monitoringEventsDatabase, kql.New(alertEpisodesQuery), azkustodata.QueryParameters(params))
	if err != nil {
		return utils.TrackError(err)
	}
	rows, err := query.ToStructs[alertEpisodeRow](data)
	if err != nil {
		return utils.TrackError(err)
	}
	c.replace(ctx, rows, refreshedAt)
	return nil
}

// alertEpisodeRow is one row of the alert episodes query.
type alertEpisodeRow struct {
	// FiredAt is when the alert started firing.
	FiredAt time.Time

	// ResolvedAt is zero while the alert is firing.
	ResolvedAt time.Time

	// PendingDuration is the pending time of the alert rule as an ISO 8601 duration. It is empty
	// when the events of the alert disagree on it.
	PendingDuration string

	// Labels holds the labels of the alert as a JSON object.
	Labels string
}

// replace builds the snapshot from the rows. The namespace and resource_id labels say which
// HCP an alert belongs to. An alert that cannot be used is skipped, so that it cannot block
// the regional observation.
//
// rows is the result of the query, and refreshedAt is when that query started.
func (c *CachedReader) replace(ctx context.Context, rows []alertEpisodeRow, refreshedAt time.Time) {
	byNamespace, byHCPResourceID := map[string][]episode{}, map[string][]episode{}
	skipped := 0
	for _, row := range rows {
		labels := map[string]string{}
		if err := json.Unmarshal([]byte(row.Labels), &labels); err != nil {
			skipped++
			continue
		}
		// An alert with a hostedcontrolplane label is about an object inside the customer's
		// cluster and not about the control plane, so it is left out.
		if len(labels["hostedcontrolplane"]) > 0 {
			continue
		}
		namespace, hcpResourceID, alertName := labels["namespace"], strings.ToLower(labels["resource_id"]), labels["alertname"]
		// An alert that names neither a namespace nor an HCP belongs to no HCP.
		if len(namespace) == 0 && len(hcpResourceID) == 0 {
			continue
		}
		if len(alertName) == 0 || row.FiredAt.IsZero() {
			skipped++
			continue
		}
		e := episode{
			alertName:     alertName,
			hcpResourceID: hcpResourceID,
			workload:      workload(labels),
			pendingSince:  pendingSince(row.FiredAt, row.PendingDuration),
			firedAt:       row.FiredAt,
			resolvedAt:    row.ResolvedAt,
		}
		if len(namespace) == 0 {
			byHCPResourceID[hcpResourceID] = append(byHCPResourceID[hcpResourceID], e)
		} else {
			byNamespace[namespace] = append(byNamespace[namespace], e)
		}
	}
	// The same episodes are skipped on every refresh until they leave the table.
	if skipped > 0 {
		utils.LoggerFromContext(ctx).Info("Skipped unusable alert episodes", "count", skipped)
	}
	c.episodes.Store(&snapshot{refreshedAt: refreshedAt, byNamespace: byNamespace, byHCPResourceID: byHCPResourceID})
}
