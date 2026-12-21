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

package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	_ "embed"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	hcprecoveryv1alpha1 "github.com/Azure/ARO-HCP/hcp-recovery/pkg/apis/hcprecovery/v1alpha1"
	"github.com/Azure/ARO-HCP/internal/backup"
)

//go:embed etcd/restore-member.sh
var restoreMemberScript string

const (
	// recoveryNameLabel ties a worker pod back to the HCPRecovery that created it. Pods
	// in the control-plane namespace are found through the namespace index like every
	// other object there; pods in the controller's own namespace are found through this.
	recoveryNameLabel = "hcprecovery.aro-hcp.azure.com/recovery-name"

	// App labels for the worker pods. None of them may be "etcd": the preparation steps
	// select etcd pods and PVCs by app=etcd, and a worker pod answering that selector
	// would make them conclude the control plane is still running.
	etcdHolderApp       = "etcd-holder"
	etcdRestoreApp      = "etcd-restore"
	snapshotTransferApp = "etcd-snapshot-transfer"
	etcdHealthCheckApp  = "etcd-health-check"

	// holderContainerName is the container in a holder pod that has the etcd PVC mounted.
	holderContainerName = "holder"
	// workerContainerName is the single container in the recovery worker pods.
	workerContainerName = "worker"

	// etcdDataMountPath is where the etcd PVC is mounted, matching the etcd StatefulSet,
	// so backup.db and the data directory sit at the paths the backup hook used.
	etcdDataMountPath = "/var/lib"
	etcdDataDirPath   = etcdDataMountPath + "/data"
	// etcdPVCPrefix is the StatefulSet volume claim template name; data-etcd-0 belongs to
	// the etcd-0 pod.
	etcdPVCPrefix = "data-etcd-"
	// etcdPeerPort and etcdDiscoveryService form the peer URLs baked into the restored
	// data directory, so they must match what the etcd StatefulSet advertises.
	etcdPeerPort         = "2380"
	etcdDiscoveryService = "etcd-discovery"

	// etcdInitialClusterToken and etcdRevisionBump must be identical for every member or
	// they will not form one cluster. See docs/etcd-restore.md step 8.
	etcdInitialClusterToken = "etcd-cluster"
	etcdRevisionBump        = "1000000000"

	// recoveryImageGroup must stay equal to the GID in `USER 65532:65532` in
	// hcp-recovery/Dockerfile. Worker pods that mount an emptyDir take it as FSGroup so
	// the non-root user the image runs as owns what it writes there.
	recoveryImageGroup = int64(65532)

	// snapshotStagingPath is on the transfer pod's own emptyDir, not on any etcd volume.
	snapshotStagingVolume = "staging"
	snapshotStagingDir    = "/work"
	snapshotStagingPath   = snapshotStagingDir + "/canonical-backup.db"

	// Deadlines the worker pods enforce on themselves. They are generous because the
	// controller treats a pod that gave up as a terminal failure rather than retrying.
	snapshotDistributionDeadline = 30 * 60
	etcdHealthCheckDeadline      = 10 * 60

	// etcdMembers is how many etcd members every recovery rebuilds. HyperShift sizes the
	// etcd StatefulSet from the HostedCluster's ControllerAvailabilityPolicy, and ARO-HCP
	// rejects any cluster that is not HighlyAvailable — both
	// internal/validation/validate_cluster.go and internal/admission/admit_cluster.go
	// forbid the single-replica tag on create — so the StatefulSet is always three. This
	// drives the recovery pod count, the --initial-cluster membership list, and the
	// replica count etcd is scaled back up to.
	etcdMembers = int32(3)
)

func etcdMemberName(index int32) string {
	return fmt.Sprintf("etcd-%d", index)
}

func etcdHolderPodName(index int32) string {
	return fmt.Sprintf("%s-%d", etcdHolderApp, index)
}

func etcdRestorePodName(index int32) string {
	return fmt.Sprintf("%s-%d", etcdRestoreApp, index)
}

func snapshotTransferPodName(recovery *hcprecoveryv1alpha1.HCPRecovery) string {
	return recovery.Name + "-snapshot-transfer"
}

func etcdHealthCheckPodName(recovery *hcprecoveryv1alpha1.HCPRecovery) string {
	return recovery.Name + "-etcd-health-check"
}

func etcdPeerURL(namespace string, index int32) string {
	return fmt.Sprintf("https://%s.%s.%s.svc:%s", etcdMemberName(index), etcdDiscoveryService, namespace, etcdPeerPort)
}

// etcdInitialCluster is the full membership every member is restored with. Restoring
// each member with the same list is what makes them boot as one cluster instead of
// trying to join an existing one.
func etcdInitialCluster(namespace string) string {
	entries := make([]string, 0, etcdMembers)
	for i := int32(0); i < etcdMembers; i++ {
		entries = append(entries, fmt.Sprintf("%s=%s", etcdMemberName(i), etcdPeerURL(namespace, i)))
	}
	return strings.Join(entries, ",")
}

// etcdClientEndpoints addresses every member directly rather than going through the
// client service, so the health check can compare what each member individually reports.
func etcdClientEndpoints(namespace string) string {
	entries := make([]string, 0, etcdMembers)
	for i := int32(0); i < etcdMembers; i++ {
		entries = append(entries, fmt.Sprintf("https://%s.%s.%s.svc:%s",
			etcdMemberName(i), etcdDiscoveryService, namespace, backup.EtcdClientPort))
	}
	return strings.Join(entries, ",")
}

func holderPodNames() []string {
	names := make([]string, 0, etcdMembers)
	for i := int32(0); i < etcdMembers; i++ {
		names = append(names, etcdHolderPodName(i))
	}
	return names
}

// workerPodLabels identify a worker pod both by what it does and by which recovery owns
// it, so the informer handlers can route its events back to that recovery.
func workerPodLabels(recovery *hcprecoveryv1alpha1.HCPRecovery, app string) map[string]string {
	return map[string]string{
		"app":                             app,
		recoveryNameLabel:                 recovery.Name,
		restoreControlPlaneNamespaceLabel: recovery.Spec.ControlPlaneNamespace,
	}
}

// etcdVolumePod builds a pod that mounts one etcd PVC. It reuses the etcd image and pod
// identity from the restored StatefulSet so the tools match and restored files keep the
// ownership etcd expects, and it copies the StatefulSet's scheduling constraints so the
// pod lands somewhere its zone-bound volume can follow. The StatefulSet's affinity is
// deliberately not copied: it spreads etcd members apart, which would leave these pods
// unschedulable against volumes that are already placed.
func etcdVolumePod(
	recovery *hcprecoveryv1alpha1.HCPRecovery,
	etcdStatefulSet *appsv1.StatefulSet,
	name, app string,
	index int32,
	command []string,
	env []corev1.EnvVar,
) (*corev1.Pod, error) {
	template := etcdStatefulSet.Spec.Template.Spec
	image := ""
	for _, container := range template.Containers {
		if container.Name == backup.EtcdContainerName {
			image = container.Image
			break
		}
	}
	if image == "" {
		return nil, fmt.Errorf("StatefulSet %s/%s has no etcd container with an image",
			etcdStatefulSet.Namespace, etcdStatefulSet.Name)
	}
	securityContext := &corev1.PodSecurityContext{}
	if template.SecurityContext != nil {
		securityContext.RunAsUser = template.SecurityContext.RunAsUser
		securityContext.FSGroup = template.SecurityContext.FSGroup
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: recovery.Spec.ControlPlaneNamespace,
			Labels:    workerPodLabels(recovery, app),
		},
		Spec: corev1.PodSpec{
			RestartPolicy:   corev1.RestartPolicyNever,
			SecurityContext: securityContext,
			// These pods only touch their mounted volume, so they get no API credentials.
			AutomountServiceAccountToken: ptr.To(false),
			NodeSelector:                 template.NodeSelector,
			Tolerations:                  template.Tolerations,
			PriorityClassName:            template.PriorityClassName,
			Containers: []corev1.Container{{
				Name:                     containerNameFor(app),
				Image:                    image,
				Command:                  command,
				Env:                      env,
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "data",
					MountPath: etcdDataMountPath,
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: "data",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: fmt.Sprintf("%s%d", etcdPVCPrefix, index),
					},
				},
			}},
		},
	}, nil
}

func containerNameFor(app string) string {
	if app == etcdHolderApp {
		return holderContainerName
	}
	return workerContainerName
}

// etcdVolumePodWork is everything about a holder or restore pod that this controller
// decides, as opposed to what it copies from the StatefulSet Velero restored. It is
// separate from etcdVolumePod so an existing pod can be checked for drift without
// reading that StatefulSet: the image and pod identity come from there, but the script
// and its inputs come from here — and the script is what a controller upgrade changes.
// Everything below is built from constants, the control-plane namespace, and the member
// index, so the same call reproduces exactly what a running pod was given.
func etcdVolumePodWork(namespace, app string, index int32) ([]string, []corev1.EnvVar) {
	if app == etcdHolderApp {
		return []string{"/bin/sh", "-c", "sleep infinity"}, nil
	}
	return []string{"/bin/sh", "-c", restoreMemberScript},
		[]corev1.EnvVar{
			{Name: "ETCD_MEMBER", Value: etcdMemberName(index)},
			{Name: "INITIAL_CLUSTER", Value: etcdInitialCluster(namespace)},
			{Name: "INITIAL_ADVERTISE_PEER_URLS", Value: etcdPeerURL(namespace, index)},
			{Name: "INITIAL_CLUSTER_TOKEN", Value: etcdInitialClusterToken},
			{Name: "BUMP_REVISION", Value: etcdRevisionBump},
			{Name: "SNAPSHOT_PATH", Value: backup.EtcdSnapshotPath},
			{Name: "DATA_DIR", Value: etcdDataDirPath},
		}
}

// etcdHolderPod keeps one etcd PVC mounted and does nothing else. The volumes are in
// different availability zones, so this is the only way to reach a volume's contents
// from somewhere that can also reach the others.
func etcdHolderPod(recovery *hcprecoveryv1alpha1.HCPRecovery, etcdStatefulSet *appsv1.StatefulSet, index int32) (*corev1.Pod, error) {
	command, env := etcdVolumePodWork(recovery.Spec.ControlPlaneNamespace, etcdHolderApp, index)
	return etcdVolumePod(recovery, etcdStatefulSet, etcdHolderPodName(index), etcdHolderApp, index, command, env)
}

// etcdRestorePod rebuilds one member's data directory from the distributed snapshot.
func etcdRestorePod(recovery *hcprecoveryv1alpha1.HCPRecovery, etcdStatefulSet *appsv1.StatefulSet, index int32) (*corev1.Pod, error) {
	command, env := etcdVolumePodWork(recovery.Spec.ControlPlaneNamespace, etcdRestoreApp, index)
	return etcdVolumePod(recovery, etcdStatefulSet, etcdRestorePodName(index), etcdRestoreApp, index, command, env)
}

// recoveryWorkerPod builds a pod that drives work in other pods over the Kubernetes API.
// It runs in the controller's namespace, which mounts no etcd volume and lets it carry
// an owner reference to the HCPRecovery, so it is garbage collected if the recovery is
// deleted while it is still running.
func recoveryWorkerPod(
	recovery *hcprecoveryv1alpha1.HCPRecovery,
	name, app, image, serviceAccount string,
	arguments []string,
	volumes []corev1.Volume,
	volumeMounts []corev1.VolumeMount,
) *corev1.Pod {
	securityContext := &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true)}
	// Only pods that write to a mounted volume need the image's group applied to it; the
	// health check mounts nothing.
	if len(volumes) > 0 {
		securityContext.FSGroup = ptr.To(recoveryImageGroup)
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: recovery.Namespace,
			Labels:    workerPodLabels(recovery, app),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(recovery,
				hcprecoveryv1alpha1.SchemeGroupVersion.WithKind("HCPRecovery"))},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:      corev1.RestartPolicyNever,
			ServiceAccountName: serviceAccount,
			SecurityContext:    securityContext,
			Containers: []corev1.Container{{
				Name:    workerContainerName,
				Image:   image,
				Command: []string{"/hcp-recovery"},
				Args:    arguments,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				// On success the worker writes its result here; on failure the tail of its
				// logs lands here instead, so the controller can surface either in a
				// condition without streaming logs.
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				VolumeMounts:             volumeMounts,
			}},
			Volumes: volumes,
		},
	}
}

// snapshotTransferPod copies the canonical snapshot onto every etcd volume via the
// holder pods, staging it on its own emptyDir because no pod can mount all the volumes.
func snapshotTransferPod(recovery *hcprecoveryv1alpha1.HCPRecovery, image, serviceAccount string) *corev1.Pod {
	return recoveryWorkerPod(recovery, snapshotTransferPodName(recovery), snapshotTransferApp,
		image, serviceAccount,
		[]string{
			"distribute-snapshot",
			"--namespace=" + recovery.Spec.ControlPlaneNamespace,
			"--canonical-pod=" + etcdHolderPodName(0),
			"--canonical-member=" + etcdMemberName(0),
			"--holder-pods=" + strings.Join(holderPodNames(), ","),
			"--container=" + holderContainerName,
			"--snapshot-path=" + backup.EtcdSnapshotPath,
			"--staging-path=" + snapshotStagingPath,
			"--deadline=" + strconv.Itoa(snapshotDistributionDeadline) + "s",
		},
		[]corev1.Volume{{
			Name:         snapshotStagingVolume,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}},
		[]corev1.VolumeMount{{Name: snapshotStagingVolume, MountPath: snapshotStagingDir}},
	)
}

// etcdHealthCheckPod asks the restored etcd whether it is one in-sync cluster.
func etcdHealthCheckPod(recovery *hcprecoveryv1alpha1.HCPRecovery, image, serviceAccount string) *corev1.Pod {
	return recoveryWorkerPod(recovery, etcdHealthCheckPodName(recovery), etcdHealthCheckApp,
		image, serviceAccount,
		[]string{
			"check-etcd-health",
			"--namespace=" + recovery.Spec.ControlPlaneNamespace,
			"--pod=" + etcdMemberName(0),
			"--container=" + backup.EtcdContainerName,
			"--endpoints=" + etcdClientEndpoints(recovery.Spec.ControlPlaneNamespace),
			"--expected-members=" + strconv.Itoa(int(etcdMembers)),
			"--cacert=" + backup.EtcdCACertPath,
			"--cert=" + backup.EtcdClientCert,
			"--key=" + backup.EtcdClientKey,
			// Sourced from the same constant the restore pods bump by, so the floor
			// cannot drift away from what the restore actually applied.
			"--min-revision=" + etcdRevisionBump,
			"--deadline=" + strconv.Itoa(etcdHealthCheckDeadline) + "s",
		},
		nil, nil,
	)
}

// podResult reports what a worker pod has to say for itself. message is the container's
// termination message, which is the worker's own result on success and the tail of its
// logs on failure, falling back to the pod-level status when the container never ran.
func podResult(pod *corev1.Pod) (phase corev1.PodPhase, message string) {
	message = pod.Status.Message
	for _, status := range pod.Status.ContainerStatuses {
		if terminated := status.State.Terminated; terminated != nil {
			if terminated.Message != "" {
				message = terminated.Message
			} else if terminated.Reason != "" {
				message = fmt.Sprintf("container %s terminated with exit code %d (%s)",
					status.Name, terminated.ExitCode, terminated.Reason)
			}
		}
	}
	return pod.Status.Phase, strings.TrimSpace(message)
}

// workerPodOwnedBy reports whether a worker pod found by its name is this recovery's.
// A fixed pod name alone does not establish whose result it is.
//
// Pods in the controller's own namespace carry a controller owner reference, the
// strongest statement available, so it is required there: it distinguishes even an
// earlier recovery that happened to have this name, because the UID differs. The holder
// and restore pods are cross-namespace, where owner references are neither set nor
// honoured by garbage collection, so for them the recovery-name label is the only
// identity there is.
func workerPodOwnedBy(existing *corev1.Pod, recovery *hcprecoveryv1alpha1.HCPRecovery) bool {
	if existing.Labels[recoveryNameLabel] != recovery.Name {
		return false
	}
	if existing.Namespace == recovery.Namespace {
		return metav1.IsControlledBy(existing, recovery)
	}
	return true
}

// etcdVolumePodCurrent reports whether an existing holder or restore pod is this
// recovery's and runs what this controller would run now. It deliberately takes no
// desired pod and makes no API call: the parts that can drift are reproducible from
// etcdVolumePodWork alone, so the live StatefulSet read stays on the create path where
// a pod is actually being built.
//
// The image is deliberately not compared. It is whatever StatefulSet Velero restored,
// the restore happens once before any holder exists, and comparing it would mean
// reading that StatefulSet on every pass to detect a change that cannot occur
// mid-recovery.
func etcdVolumePodCurrent(existing *corev1.Pod, recovery *hcprecoveryv1alpha1.HCPRecovery, app string, index int32) bool {
	if !workerPodOwnedBy(existing, recovery) {
		return false
	}
	if existing.Labels["app"] != app {
		return false
	}
	if len(existing.Spec.Containers) != 1 || existing.Spec.Containers[0].Name != containerNameFor(app) {
		return false
	}
	command, env := etcdVolumePodWork(recovery.Spec.ControlPlaneNamespace, app, index)
	container := existing.Spec.Containers[0]
	if !slices.Equal(container.Command, command) {
		return false
	}
	// Compare env by name and value only: the API server defaults other fields on the
	// stored object, and a difference there says nothing about what the pod is running.
	return slices.EqualFunc(container.Env, env, func(a, b corev1.EnvVar) bool {
		return a.Name == b.Name && a.Value == b.Value
	})
}

// workerPodMatches checks the recovery owner, container images and command lines.
// A fixed pod name alone does not establish whose result it is or what produced it.
// Ignore API-defaulted fields so a matching pod can be reused.
func workerPodMatches(existing, desired *corev1.Pod, recovery *hcprecoveryv1alpha1.HCPRecovery) bool {
	// A same-named pod belonging to a different HCPRecovery, or to an earlier one with
	// this name, is not ours to read.
	if !workerPodOwnedBy(existing, recovery) {
		return false
	}
	if len(existing.Spec.Containers) != len(desired.Spec.Containers) {
		return false
	}
	for i, container := range existing.Spec.Containers {
		want := desired.Spec.Containers[i]
		if container.Image != want.Image ||
			!slices.Equal(container.Command, want.Command) ||
			!slices.Equal(container.Args, want.Args) {
			return false
		}
	}
	return true
}

// workerPodSelector matches this recovery's worker pods of the given kinds. Scoping by
// recovery name keeps two recoveries in the same namespace from deleting each other's
// pods, which also stops a stale pod from a previous attempt being mistaken for a
// current one.
func workerPodSelector(recovery *hcprecoveryv1alpha1.HCPRecovery, apps ...string) (labels.Selector, error) {
	app, err := labels.NewRequirement("app", selection.In, apps)
	if err != nil {
		return nil, fmt.Errorf("failed to build worker pod app selector: %w", err)
	}
	owner, err := labels.NewRequirement(recoveryNameLabel, selection.Equals, []string{recovery.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to build worker pod owner selector: %w", err)
	}
	return labels.NewSelector().Add(*app, *owner), nil
}

// workerPodAction is what ensureWorkerPod did about the pod it was asked for.
type workerPodAction int

const (
	// workerPodReused means an existing pod is this recovery's and runs current code, so
	// its result can be trusted.
	workerPodReused workerPodAction = iota
	// workerPodCreated means the pod did not exist and was created.
	workerPodCreated
	// workerPodReplaced means a foreign or outdated pod was deleted so a current one can
	// take its place.
	workerPodReplaced
	// workerPodDeleting means a delete is still in flight and the replacement cannot be
	// created yet.
	workerPodDeleting
)

// ensureWorkerPod reuses a matching worker pod or deletes a mismatched one.
// It creates the desired pod when the name is available.
func (c *RecoveryController) ensureWorkerPod(
	ctx context.Context, recovery *hcprecoveryv1alpha1.HCPRecovery, desired *corev1.Pod,
) (workerPodAction, error) {
	existing, err := c.podLister.Pods(desired.Namespace).Get(desired.Name)
	switch {
	case apierrors.IsNotFound(err):
		_, err := c.kubeClientset.CoreV1().Pods(desired.Namespace).
			Create(ctx, desired, metav1.CreateOptions{FieldManager: fieldManager})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return workerPodCreated, fmt.Errorf("failed to create worker pod %s/%s: %w",
				desired.Namespace, desired.Name, err)
		}
		return workerPodCreated, nil
	case err != nil:
		return workerPodReused, fmt.Errorf("failed to get worker pod %s/%s: %w",
			desired.Namespace, desired.Name, err)
	}

	if existing.DeletionTimestamp != nil {
		// The deletion event brings us back, and the create would be rejected until the
		// name is free.
		return workerPodDeleting, nil
	}
	if workerPodMatches(existing, desired, recovery) {
		return workerPodReused, nil
	}

	klog.FromContext(ctx).Info("Replacing a worker pod that this controller did not build",
		"pod", desired.Namespace+"/"+desired.Name)
	if err := c.deleteStaleWorkerPod(ctx, existing); err != nil {
		return workerPodReplaced, err
	}
	return workerPodReplaced, nil
}

// deleteStaleWorkerPod removes a pod that holds a worker pod's name but is not this
// recovery's, or no longer runs what this controller would run. It is the only
// mechanism allowed to delete a pod this recovery did not create, which is why the
// UID precondition is not optional: the lister is a cache, so without it a stale read
// could delete the replacement created on an earlier pass rather than the pod that was
// examined.
func (c *RecoveryController) deleteStaleWorkerPod(ctx context.Context, existing *corev1.Pod) error {
	err := c.kubeClientset.CoreV1().Pods(existing.Namespace).Delete(ctx, existing.Name,
		metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &existing.UID}})
	// A conflict means the UID moved on, so the pod examined here is already gone.
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return fmt.Errorf("failed to delete stale worker pod %s/%s: %w",
			existing.Namespace, existing.Name, err)
	}
	return nil
}

// deleteWorkerPods deletes at most one matching pod per call, mirroring deleteEtcdPVCs
// so each reconcile performs a single mutating action. An empty cache is confirmed
// against the API server before reporting that none remain, because the next step
// either mounts the volumes these pods hold or starts etcd on top of them.
func (c *RecoveryController) deleteWorkerPods(
	ctx context.Context, namespace string, selector labels.Selector,
) (acted bool, remaining bool, err error) {
	pods, err := c.podLister.Pods(namespace).List(selector)
	if err != nil {
		return false, true, fmt.Errorf("failed to list worker pods from cache in namespace %q: %w", namespace, err)
	}
	// Listers return cache order, which is arbitrary. Deleting in a stable order keeps a
	// repeated failure reporting the same pod, so the condition settles instead of
	// flapping between names and rewriting status on every retry.
	slices.SortFunc(pods, func(a, b *corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		// The UID precondition keeps a stale cache read from deleting a replacement that
		// already took this name, the same guarantee reapTerminalPod gives.
		err := c.kubeClientset.CoreV1().Pods(namespace).Delete(ctx, pod.Name,
			metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}})
		// A conflict means the UID moved on, so the pod examined here is already gone.
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return false, true, fmt.Errorf("failed to delete worker pod %s/%s: %w", namespace, pod.Name, err)
		}
		return true, true, nil
	}
	if len(pods) > 0 {
		// Everything left is already terminating; its deletion event brings us back.
		return false, true, nil
	}

	livePods, err := c.kubeClientset.CoreV1().Pods(namespace).
		List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return false, true, fmt.Errorf("failed to list worker pods from API server in namespace %q: %w", namespace, err)
	}
	return false, len(livePods.Items) > 0, nil
}

// podReady reports whether every container in a running pod is ready.
func podReady(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
