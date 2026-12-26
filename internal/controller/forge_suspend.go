/*
Copyright 2026 Dan Molik.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	zalandov1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	valkeyv1 "hyperspike.io/valkey-operator/api/v1"
)

// spec.suspend stops every pod of a Forge and keeps its data. The forge
// goes first, once no backup or restore needs its pod, then Valkey, then
// Postgres; resuming runs the ordinary reconcile, which starts them in the
// opposite order, since it waits for the database and cache before it
// scales the forge back up.

const (
	// conditionSuspended is True once every pod of a suspended Forge has
	// stopped, and False with reasonSuspending while they stop. It is
	// removed when the Forge resumes.
	conditionSuspended = "Suspended"
	// reasonSuspended is the Ready condition's, and the stopped
	// components' conditions', reason while the Forge is suspended.
	reasonSuspended = "Suspended"
	// reasonSuspending is the reason while the pods stop.
	reasonSuspending = "Suspending"

	// CloudNativePG stops a Cluster's pods, keeping its PVCs, while this
	// annotation is "on", and reports it in the condition of the same name.
	cnpgHibernation = "cnpg.io/hibernation"
	// The Valkey operator does the same with this annotation, reporting it
	// in the Hibernated condition.
	valkeyHibernation          = "hyperspike.io/hibernation"
	valkeyConditionHibernated  = "Hibernated"
	valkeyHibernationRefused   = "Refused"
	hibernationOn              = "on"
	suspendPollInterval        = 5 * time.Second
	suspendStoppedMessage      = "the forge is suspended"
	suspendValkeyRefusedFormat = "suspended, but Valkey %s refused to hibernate and keeps running: %s"
)

// suspend brings a Forge with spec.suspend to a stop, one step per
// reconcile where a step has to wait. The owned StatefulSet, Deployments,
// Valkey and CloudNativePG Cluster and the watched Backups requeue the Forge
// as they change; Zalando's StatefulSet isn't watched and is polled.
func (r *ForgeReconciler) suspend(ctx context.Context, gitea *hyperv1.Forge) (ctrl.Result, error) {
	sts, err := r.controlledStatefulSet(ctx, gitea)
	if err != nil {
		return ctrl.Result{}, err
	}
	if sts != nil && ptr.Deref(sts.Spec.Replicas, 1) > 0 {
		// The forge pod runs the restore and the backups, in anvil.
		if restoring(gitea) {
			if !stsUp(sts) {
				r.suspending(gitea, "waiting for the restore to finish before stopping the forge")
				return ctrl.Result{}, nil
			}
			r.markRestored(gitea)
		}
		busy, err := r.backupInFlight(ctx, gitea, stsUp(sts))
		if err != nil {
			return ctrl.Result{}, err
		}
		if busy != "" {
			r.suspending(gitea, fmt.Sprintf("waiting for backup %s to finish before stopping the forge", busy))
			return ctrl.Result{}, nil
		}
		sts.Spec.Replicas = new(int32(0))
		if err := r.Update(ctx, sts); err != nil {
			return ctrl.Result{}, err
		}
	}
	for _, name := range []string{mcpName(gitea), anubisName(gitea), wafName(gitea)} {
		if err := r.scaleDeploymentToZero(ctx, gitea, name); err != nil {
			return ctrl.Result{}, err
		}
	}
	if sts != nil && sts.Status.Replicas > 0 {
		r.suspending(gitea, "waiting for the forge's pod to stop")
		return ctrl.Result{}, nil
	}
	markStopped(gitea, conditionInstanceReady, conditionMCPReady)

	valkeyRefused := ""
	if gitea.Spec.Valkey {
		stopped, refused, controlled, err := r.hibernateValkey(ctx, gitea)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !stopped && refused == "" {
			r.suspending(gitea, "waiting for Valkey to hibernate")
			if !r.watched[kindValkey] || !controlled {
				return ctrl.Result{RequeueAfter: suspendPollInterval}, nil
			}
			return ctrl.Result{}, nil
		}
		valkeyRefused = refused
		if refused == "" {
			markStopped(gitea, conditionCacheReady)
		}
	}

	stopped, watched, err := r.hibernatePostgres(ctx, gitea)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !stopped {
		r.suspending(gitea, "waiting for Postgres to stop")
		if !watched {
			return ctrl.Result{RequeueAfter: suspendPollInterval}, nil
		}
		return ctrl.Result{}, nil
	}
	markStopped(gitea, conditionDatabaseReady)

	message := suspendStoppedMessage
	if valkeyRefused != "" {
		message = fmt.Sprintf(suspendValkeyRefusedFormat, gitea.Name+"-valkey", valkeyRefused)
	}
	if !meta.IsStatusConditionTrue(gitea.Status.Conditions, conditionSuspended) {
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, reasonSuspended, "Suspend", "%s", message)
	}
	markGitea(gitea, conditionSuspended, metav1.ConditionTrue, reasonSuspended, message)
	markReady(gitea, false, reasonSuspended, message)
	return ctrl.Result{}, nil
}

// suspending reports a suspend that is under way, announcing its start once.
func (r *ForgeReconciler) suspending(gitea *hyperv1.Forge, message string) {
	if c := meta.FindStatusCondition(gitea.Status.Conditions, conditionSuspended); c == nil || c.Status == metav1.ConditionTrue {
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, reasonSuspending, "Suspend",
			"Suspending: %s", message)
	}
	markGitea(gitea, conditionSuspended, metav1.ConditionFalse, reasonSuspending, message)
	markReady(gitea, false, reasonSuspending, message)
}

// resumed clears a suspension once spec.suspend is off; the rest of the
// reconcile starts the pods again and reports their progress in Ready.
func (r *ForgeReconciler) resumed(gitea *hyperv1.Forge) {
	if meta.FindStatusCondition(gitea.Status.Conditions, conditionSuspended) == nil {
		return
	}
	r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Resuming", "Resume",
		"spec.suspend is off: starting the database, the cache and the forge")
	meta.RemoveStatusCondition(&gitea.Status.Conditions, conditionSuspended)
}

// markStopped reports the components behind conditionTypes as stopped by
// the suspension. Only conditions already reported are changed, so a
// component the Forge doesn't run doesn't gain one.
func markStopped(gitea *hyperv1.Forge, conditionTypes ...string) {
	for _, t := range conditionTypes {
		if meta.FindStatusCondition(gitea.Status.Conditions, t) != nil {
			markGitea(gitea, t, metav1.ConditionFalse, reasonSuspended, suspendStoppedMessage)
		}
	}
}

// controlledStatefulSet returns the forge's StatefulSet, or nil when there
// is none or the Forge doesn't control it.
func (r *ForgeReconciler) controlledStatefulSet(ctx context.Context, gitea *hyperv1.Forge) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	err := r.Get(ctx, types.NamespacedName{Name: gitea.Name, Namespace: gitea.Namespace}, sts)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(sts, gitea) {
		return nil, nil
	}
	return sts, nil
}

// backupInFlight names a Backup of the Forge that anvil is writing, or will
// pick up from a forge pod that is up, or returns "". Stopping the pod
// would cut it short. A Pending Backup with no pod up to take it waits for
// the Forge to resume instead of holding up the suspension.
func (r *ForgeReconciler) backupInFlight(ctx context.Context, gitea *hyperv1.Forge, podUp bool) (string, error) {
	backups, err := r.instanceBackups(ctx, gitea)
	if err != nil {
		return "", err
	}
	for _, b := range backups {
		if !b.DeletionTimestamp.IsZero() {
			continue
		}
		if b.Status.Phase == hyperv1.BackupRunning || (podUp && b.Status.Phase == hyperv1.BackupPending) {
			return b.Name, nil
		}
	}
	return "", nil
}

// scaleDeploymentToZero scales a Deployment the Forge controls to no pods.
// Its upsert sets the replicas again when the Forge resumes.
func (r *ForgeReconciler) scaleDeploymentToZero(ctx context.Context, gitea *hyperv1.Forge, name string) error {
	dep := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: gitea.Namespace}, dep)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(dep, gitea) || ptr.Deref(dep.Spec.Replicas, 1) == 0 {
		return nil
	}
	dep.Spec.Replicas = new(int32(0))
	return r.Update(ctx, dep)
}

// hibernateValkey asks the Forge's Valkey to hibernate. It reports whether
// its pods have stopped, why the Valkey operator refused, if it did (a
// Valkey whose data wouldn't survive, which keeps running), and whether the
// Forge controls it, so its status changes requeue the Forge. No Valkey, or
// no Valkey CRD, is stopped.
func (r *ForgeReconciler) hibernateValkey(ctx context.Context, gitea *hyperv1.Forge) (stopped bool, refused string, controlled bool, err error) {
	vk := &valkeyv1.Valkey{}
	err = r.Get(ctx, types.NamespacedName{Name: gitea.Name + "-valkey", Namespace: gitea.Namespace}, vk)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return true, "", false, nil
	}
	if err != nil {
		return false, "", false, err
	}
	controlled = metav1.IsControlledBy(vk, gitea)
	if vk.Annotations[valkeyHibernation] != hibernationOn {
		if vk.Annotations == nil {
			vk.Annotations = map[string]string{}
		}
		vk.Annotations[valkeyHibernation] = hibernationOn
		if err := r.Update(ctx, vk); err != nil {
			return false, "", controlled, err
		}
		return false, "", controlled, nil
	}
	c := meta.FindStatusCondition(vk.Status.Conditions, valkeyConditionHibernated)
	switch {
	case c == nil:
		return false, "", controlled, nil
	case c.Status == metav1.ConditionTrue:
		return true, "", controlled, nil
	case c.Reason == valkeyHibernationRefused:
		return false, c.Message, controlled, nil
	}
	return false, "", controlled, nil
}

// hibernatePostgres stops the Forge's Postgres, keeping its volumes:
// CloudNativePG through its hibernation annotation, Zalando by scaling the
// cluster to no instances, whose StatefulSet keeps its claims (the
// operator's default persistent_volume_claim_retention_policy). It reports
// whether the pods have stopped, and whether a change requeues the Forge;
// Zalando's StatefulSet isn't watched. A missing cluster is stopped.
func (r *ForgeReconciler) hibernatePostgres(ctx context.Context, gitea *hyperv1.Forge) (stopped, watched bool, err error) {
	key := types.NamespacedName{Name: postgresName(gitea), Namespace: gitea.Namespace}
	if gitea.Spec.Postgres.Provider == Cnpg {
		cluster := &cnpgv1.Cluster{}
		if err := r.Get(ctx, key, cluster); err != nil {
			return apierrors.IsNotFound(err), false, client.IgnoreNotFound(err)
		}
		watched = r.watched[kindCNPG] && metav1.IsControlledBy(cluster, gitea)
		if cluster.Annotations[cnpgHibernation] != hibernationOn {
			if cluster.Annotations == nil {
				cluster.Annotations = map[string]string{}
			}
			cluster.Annotations[cnpgHibernation] = hibernationOn
			return false, watched, r.Update(ctx, cluster)
		}
		return meta.IsStatusConditionTrue(cluster.Status.Conditions, cnpgHibernation), watched, nil
	}
	pg := &zalandov1.Postgresql{}
	if err := r.Get(ctx, key, pg); err != nil {
		return apierrors.IsNotFound(err), false, client.IgnoreNotFound(err)
	}
	if pg.Spec.NumberOfInstances != 0 {
		pg.Spec.NumberOfInstances = 0
		return false, false, r.Update(ctx, pg)
	}
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, key, sts); err != nil {
		return apierrors.IsNotFound(err), false, client.IgnoreNotFound(err)
	}
	return ptr.Deref(sts.Spec.Replicas, 1) == 0 && sts.Status.Replicas == 0, false, nil
}

// zalandoPodsReady reports whether the Zalando cluster's StatefulSet has a
// ready pod. The cluster's status stays Running while it is scaled to no
// instances, so after a suspension it alone doesn't say the database is
// back. A cluster without a StatefulSet in view is left to its status.
func (r *ForgeReconciler) zalandoPodsReady(ctx context.Context, gitea *hyperv1.Forge) (bool, error) {
	sts := &appsv1.StatefulSet{}
	err := r.Get(ctx, types.NamespacedName{Name: postgresName(gitea), Namespace: gitea.Namespace}, sts)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return sts.Status.ReadyReplicas > 0, nil
}
