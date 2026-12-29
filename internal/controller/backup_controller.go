/*
Copyright 2026.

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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

// backupFinalizer deletes a Backup's files when the Backup is deleted.
const backupFinalizer = "backup.hyperspike.io/finalizer"

// backupRetry is how soon a Backup waiting on its Gitea is looked at again.
const backupRetry = 10 * time.Second

// BackupReconciler accepts Backups, choosing where each is written, and
// deletes a Backup's files when it is deleted. The backup itself is written by
// the instance's anvil sidecar, which watches for accepted (Pending) Backups
// and reports progress in their status.
type BackupReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	// NewObjectClient builds the cloud client that deletes a Backup's files.
	// Nil means hclient.NewObjectClient.
	NewObjectClient func(context.Context, *hclient.ObjectOpts) (hclient.ObjectClient, error)
	// NewRGW builds the client that deletes a rook Backup's files. Nil
	// means hclient.NewRGW.
	NewRGW func(context.Context, hclient.RGWOpts) hclient.RGW
	// OperatorNamespace is where the claims of rook backup buckets are.
	OperatorNamespace string
}

// +kubebuilder:rbac:groups=hyperspike.io,resources=backups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=hyperspike.io,resources=backups/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=hyperspike.io,resources=backups/finalizers,verbs=update

func (r *BackupReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	backup := &hyperv1.Backup{}
	if err := r.Get(ctx, req.NamespacedName, backup); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if onHagane(backup.Spec.Instance) {
		// Hagane's backups are its own (hagane backup); no Job runs.
		if controllerutil.RemoveFinalizer(backup, backupFinalizer) {
			if err := r.Update(ctx, backup); err != nil {
				return reconcile.Result{}, err
			}
		}
		if !backup.DeletionTimestamp.IsZero() || backup.Status.Phase == hyperv1.BackupFailed {
			return reconcile.Result{}, nil
		}
		backup.Status.Phase = hyperv1.BackupFailed
		backup.Status.Message = "NotSupported: a Backup isn't something Hagane takes this way; Hagane's own backups are hagane backup's"
		return reconcile.Result{}, r.Status().Update(ctx, backup)
	}
	if !backup.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, backup)
	}
	if !controllerutil.ContainsFinalizer(backup, backupFinalizer) {
		controllerutil.AddFinalizer(backup, backupFinalizer)
		if err := r.Update(ctx, backup); err != nil {
			return reconcile.Result{}, err
		}
	}
	if backup.Status.Phase != "" {
		return reconcile.Result{}, nil
	}
	return r.accept(ctx, backup)
}

// accept validates a new Backup against its Gitea and records where it will
// be written, which moves it to Pending for anvil to pick up.
func (r *BackupReconciler) accept(ctx context.Context, backup *hyperv1.Backup) (reconcile.Result, error) {
	ref := backup.Spec.Instance
	if ref.Namespace != "" && ref.Namespace != backup.Namespace {
		return reconcile.Result{}, r.fail(ctx, backup, "spec.instance must be in the Backup's namespace")
	}
	gitea := &hyperv1.Forge{}
	if err := r.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: backup.Namespace}, gitea); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, r.fail(ctx, backup, fmt.Sprintf("Gitea %s not found", ref.Name))
		}
		return reconcile.Result{}, err
	}
	if gitea.Spec.Backup == nil {
		return reconcile.Result{}, r.fail(ctx, backup, fmt.Sprintf("Gitea %s doesn't have spec.backup set", ref.Name))
	}
	if gitea.Status.Backup == nil || gitea.Status.Backup.Bucket == "" {
		// The Gitea reconciler hasn't made the backup bucket yet.
		return reconcile.Result{RequeueAfter: backupRetry}, nil
	}
	opts := objectStorageOpts(gitea)
	if backup.Labels[backupInstanceLabel] != gitea.Name {
		if backup.Labels == nil {
			backup.Labels = map[string]string{}
		}
		backup.Labels[backupInstanceLabel] = gitea.Name
		if err := r.Update(ctx, backup); err != nil {
			return reconcile.Result{}, err
		}
	}
	backup.Status.Phase = hyperv1.BackupPending
	// The pod runs status.image until it's ready on a new spec.image, and
	// while an upgrade waits for this backup. A pre-upgrade backup names
	// the image it was taken from itself: the Forge may not have stored
	// status.image yet when this runs.
	backup.Status.Forge = image(gitea)
	if from := backup.Annotations[upgradeFromAnnotation]; from != "" {
		backup.Status.Forge = from
	} else if gitea.Status.Image != "" {
		backup.Status.Forge = gitea.Status.Image
	}
	backup.Status.Message = "waiting for anvil to start the backup"
	backup.Status.Destination = &hyperv1.BackupDestination{
		Type:     opts.CloudProvider,
		Endpoint: backupEndpoint(gitea, gitea.Status.Backup.Bucket),
		Region:   opts.Region,
		Bucket:   gitea.Status.Backup.Bucket,
		Path:     backup.Name + "/",
	}
	if backup.Spec.Offsite {
		offsite := gitea.Spec.Backup.Offsite
		if offsite == nil {
			return reconcile.Result{}, r.fail(ctx, backup, fmt.Sprintf("Gitea %s doesn't have spec.backup.offsite set", ref.Name))
		}
		if gitea.Status.Backup.Offsite == nil || gitea.Status.Backup.Offsite.Bucket == "" {
			// The Gitea reconciler hasn't made the offsite bucket yet.
			return reconcile.Result{RequeueAfter: backupRetry}, nil
		}
		// anvil writes it with the offsite key, at the provider's
		// endpoint rather than the forge's own storage's.
		backup.Status.Destination = &hyperv1.BackupDestination{
			Type:     offsite.Type,
			Endpoint: hclient.B2S3Host(offsite.Region),
			Region:   offsite.Region,
			Bucket:   gitea.Status.Backup.Offsite.Bucket,
			Path:     backup.Name + "/",
		}
	} else if opts.CloudProvider == Rook {
		// A rook bucket is where its claim says.
		rc, err := readClaim(ctx, r.Client, r.OperatorNamespace, gitea.Status.Backup.Bucket)
		if err != nil {
			return reconcile.Result{}, err
		}
		backup.Status.Destination.Endpoint = rc.opts.Endpoint
		backup.Status.Destination.Region = rc.opts.Region
	}
	return reconcile.Result{}, r.Status().Update(ctx, backup)
}

func (r *BackupReconciler) fail(ctx context.Context, backup *hyperv1.Backup, message string) error {
	r.Recorder.Eventf(backup, nil, corev1.EventTypeWarning, "BackupFailed", "Accept", "%s", message)
	backup.Status.Phase = hyperv1.BackupFailed
	backup.Status.Message = message
	backup.Status.CompletedAt = &metav1.Time{Time: time.Now()}
	return r.Status().Update(ctx, backup)
}

// finalize deletes a deleted Backup's files. While anvil is still writing
// them it waits, so no file lands after the deletion; anvil marks a backup it
// was interrupted in Failed when it restarts, and a Backup whose Gitea is gone
// can't be written any more.
func (r *BackupReconciler) finalize(ctx context.Context, backup *hyperv1.Backup) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(backup, backupFinalizer) {
		return reconcile.Result{}, nil
	}
	if backup.Status.Phase == hyperv1.BackupRunning {
		gitea := &hyperv1.Forge{}
		err := r.Get(ctx, types.NamespacedName{Name: backup.Spec.Instance.Name, Namespace: backup.Namespace}, gitea)
		if err == nil && gitea.DeletionTimestamp.IsZero() {
			return reconcile.Result{RequeueAfter: backupRetry}, nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return reconcile.Result{}, err
		}
	}
	if dest := backup.Status.Destination; dest != nil {
		if err := r.deleteFiles(ctx, dest); err != nil {
			r.Recorder.Eventf(backup, nil, corev1.EventTypeWarning, "BackupCleanupFailed", "Delete",
				"Failed to delete the backup's files in %s/%s: %v", dest.Bucket, dest.Path, err)
			return reconcile.Result{}, err
		}
	}
	controllerutil.RemoveFinalizer(backup, backupFinalizer)
	return reconcile.Result{}, r.Update(ctx, backup)
}

func (r *BackupReconciler) deleteFiles(ctx context.Context, dest *hyperv1.BackupDestination) error {
	if dest.Path == "" || dest.Path == "/" {
		// Never delete a whole bucket's worth of backups.
		return fmt.Errorf("refusing to delete backup with empty path")
	}
	if dest.Type == Rook {
		return r.deleteRookFiles(ctx, dest)
	}
	newClient := r.NewObjectClient
	if newClient == nil {
		newClient = hclient.NewObjectClient
	}
	c, err := newClient(ctx, &hclient.ObjectOpts{
		CloudProvider: dest.Type,
		Endpoint:      dest.Endpoint,
		Region:        dest.Region,
	})
	if err != nil {
		return err
	}
	ba, ok := c.(hclient.BackupAccess)
	if !ok {
		return fmt.Errorf("object storage type %s has no backups", dest.Type)
	}
	return ba.DeletePrefix(dest.Bucket, dest.Path)
}

// deleteRookFiles deletes a rook Backup's files as the owner of its bucket,
// with the keys of the bucket's claim in the operator's namespace. Without
// the claim, or Rook's CRD, the bucket is gone or no longer the operator's
// to reach, so there's nothing it can delete.
func (r *BackupReconciler) deleteRookFiles(ctx context.Context, dest *hyperv1.BackupDestination) error {
	rc, err := readClaim(ctx, r.Client, r.OperatorNamespace, dest.Bucket)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	newRGW := r.NewRGW
	if newRGW == nil {
		newRGW = hclient.NewRGW
	}
	return newRGW(ctx, rc.opts).DeletePrefix(dest.Bucket, dest.Path)
}

// SetupWithManager sets up the controller with the Manager.
func (r *BackupReconciler) SetupWithManager(mgr manager.Manager) error {
	return ctrl.ControllerManagedBy(mgr).
		For(&hyperv1.Backup{}).
		Named("backup").
		Complete(r)
}

// backupsToGitea maps a Backup to its Gitea, so the Gitea's status follows
// its Backups.
func backupsToGitea() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		b, ok := obj.(*hyperv1.Backup)
		if !ok {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Name: b.Spec.Instance.Name, Namespace: b.Namespace,
		}}}
	})
}
