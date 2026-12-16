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

package backups

import (
	"strings"

	velerov1api "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	"github.com/vmware-tanzu/velero/pkg/builder"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/internal/backup"
	"github.com/Azure/ARO-HCP/internal/controllerutils"
)

func NewScheduledBackup(resourceID, kmsKeyFingerprint, hostedClusterNamespace, controlPlaneNamespace string, backupScheduleConfig BackupScheduleConfig, paused bool) *velerov1api.Schedule {
	// Only the cluster ID from ocm-<environment>-<cluster ID> is needed for
	// uniqueness. Leave room for Velero's -YYYYMMDDHHMMSS in backup labels.
	clusterID := hostedClusterNamespace[strings.LastIndexByte(hostedClusterNamespace, '-')+1:]
	scheduleName := clusterID + "-" + backupScheduleConfig.Name
	clusterBackup := backup.NewBackup(scheduleName, resourceID, kmsKeyFingerprint, hostedClusterNamespace, controlPlaneNamespace, backupScheduleConfig.TTL)
	annotations := map[string]string{
		controllerutils.HcpClusterAzureResourceIdAnnotation: resourceID,
	}
	if kmsKeyFingerprint != "" {
		annotations[controllerutils.HcpClusterKmsKeyFingerprintAnnotation] = kmsKeyFingerprint
	}

	schedule := builder.ForSchedule("velero", scheduleName).
		CronSchedule(backupScheduleConfig.Schedule).
		Template(clusterBackup.Spec).
		ObjectMeta(func(object metav1.Object) {
			object.SetAnnotations(annotations)
		})
	s := schedule.Result()
	s.Spec.Paused = paused
	return s
}
