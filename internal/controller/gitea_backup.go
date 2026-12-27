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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

const (
	// Annotations on Gitea's ServiceAccount recording the backup bucket the
	// operator granted Gitea, and what the grant was made from, so an
	// unchanged grant costs no cloud calls and a removed one can be revoked.
	backupBucketAnnotation = "hyperspike.io/backup-bucket"
	backupHashAnnotation   = "hyperspike.io/backup-access-hash"

	// Labels on the Backups the schedule creates. backupInstanceLabel is
	// also set on Backups created by hand, by the Backup controller.
	backupInstanceLabel  = instanceLabel
	backupScheduledLabel = "hyperspike.io/scheduled"

	// BackupScheduled is the Gitea condition reporting the backup schedule.
	conditionBackupScheduled = "BackupScheduled"

	// maxMissedRuns bounds the search for the latest missed run of a
	// schedule, as the CronJob controller does.
	maxMissedRuns = 100
)

// backupBucketName returns the name of the Gitea's backup bucket. It ends in
// the instance's UID, so a Gitea deleted and created again gets a new bucket
// rather than finding the old instance's backups writable, and so the name is
// unique to this instance across the provider's global bucket namespace.
func backupBucketName(gitea *hyperv1.Forge) string {
	uid := strings.ReplaceAll(string(instanceUID(gitea)), "-", "")
	if len(uid) > 12 {
		uid = uid[:12]
	}
	full := objectPrefix(gitea) + "-backup-" + gitea.Name + "-" + gitea.Namespace + "-" + uid
	if bucketNameRE.MatchString(full) && !strings.Contains(full, ".") {
		return full
	}
	return hashedName(full, 63)
}

// principalClient is a BackupAccess that knows who Gitea reaches it as
// itself: on rook, the gateway user of the Gitea's claim.
type principalClient interface {
	Principal() hclient.Principal
}

// backupPrincipal is who Gitea reaches object storage as, for the backup
// grant. A role the user supplied (spec.objectStorage.roleArn) isn't the
// operator's to change, so it has no principal: the user grants it.
func backupPrincipal(gitea *hyperv1.Forge, c hclient.BackupAccess) (hclient.Principal, bool) {
	if pc, ok := c.(principalClient); ok {
		return pc.Principal(), true
	}
	switch objectCredentials(gitea) {
	case credentialsAccessKey:
		return hclient.Principal{User: objectUserName(gitea)}, true
	default:
		if gitea.Spec.ObjectStorage.RoleARN != "" {
			return hclient.Principal{}, false
		}
		return hclient.Principal{Role: objectUserName(gitea)}, true
	}
}

// upsertBackupStorage creates the backup bucket and lets Gitea write to it
// while spec.backup is set, and revokes that when it's unset. The bucket and
// the backups in it are kept either way.
func (r *ForgeReconciler) upsertBackupStorage(ctx context.Context, gitea *hyperv1.Forge, c hclient.ObjectClient, buckets []string) error {
	logger := log.FromContext(ctx)
	ba, ok := c.(hclient.BackupAccess)
	if !ok {
		if gitea.Spec.Backup != nil {
			return fmt.Errorf("backups need object storage type s3, gcs, azure, rook or b2")
		}
		return nil
	}
	sa, err := r.giteaSa(ctx, gitea)
	if apierrors.IsNotFound(err) && gitea.Spec.Backup == nil {
		// Nothing was granted through a ServiceAccount that doesn't exist.
		return nil
	}
	if err != nil {
		return err
	}
	granted := sa.Annotations[backupBucketAnnotation]
	who, managed := backupPrincipal(gitea, ba)

	if gitea.Spec.Backup == nil {
		if granted == "" {
			return nil
		}
		if managed {
			if err := ba.RevokeBackup(who, granted); err != nil {
				return fmt.Errorf("revoke backup access: %w", err)
			}
		}
		delete(sa.Annotations, backupBucketAnnotation)
		delete(sa.Annotations, backupHashAnnotation)
		r.Recorder.Eventf(gitea, sa, corev1.EventTypeNormal, "Updating",
			"BackupAccessRevoke", "Gitea can no longer write backup bucket %s; its backups are kept", granted)
		return r.Update(ctx, sa)
	}

	bucket := backupBucketName(gitea)
	if !slices.Contains(buckets, bucket) {
		logger.Info("creating backup bucket", "bucket", bucket)
		if err := c.CreateBucket(bucket); err != nil {
			return fmt.Errorf("create backup bucket: %w", err)
		}
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Creating",
			"BackupBucketCreate", "Backup bucket %s created", bucket)
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		who.User, who.Role, bucket, gitea.Spec.ObjectStorage.RoleARN,
		gitea.Spec.ObjectStorage.KMSKey, hclient.BucketConfigVersion,
	}, "\x00")))
	hash := hex.EncodeToString(sum[:])
	if granted == bucket && sa.Annotations[backupHashAnnotation] == hash {
		setBackupBucket(gitea, bucket)
		return nil
	}
	if managed {
		if err := ba.GrantBackup(who, bucket); err != nil {
			return fmt.Errorf("grant backup access: %w", err)
		}
	} else {
		r.Recorder.Eventf(gitea, sa, corev1.EventTypeWarning, "BackupAccess",
			"BackupAccessManual", "Grant role %s s3:ListBucket, s3:GetObject and s3:PutObject on backup bucket %s, and use of its key",
			gitea.Spec.ObjectStorage.RoleARN, bucket)
	}
	if sa.Annotations == nil {
		sa.Annotations = map[string]string{}
	}
	sa.Annotations[backupBucketAnnotation] = bucket
	sa.Annotations[backupHashAnnotation] = hash
	if err := r.Update(ctx, sa); err != nil {
		return err
	}
	setBackupBucket(gitea, bucket)
	return nil
}

// setBackupBucket records the backup bucket in status.backup.
func setBackupBucket(gitea *hyperv1.Forge, bucket string) {
	if gitea.Status.Backup == nil {
		gitea.Status.Backup = &hyperv1.GiteaBackupStatus{}
	}
	gitea.Status.Backup.Bucket = bucket
}

// revokeBackupStorage removes Gitea's access to its backup bucket before its
// object storage identity is deleted. The bucket and its backups are kept.
func (r *ForgeReconciler) revokeBackupStorage(ctx context.Context, gitea *hyperv1.Forge, c hclient.ObjectClient) error {
	ba, ok := c.(hclient.BackupAccess)
	if !ok {
		return nil
	}
	bucket := ""
	if sa, err := r.giteaSa(ctx, gitea); err == nil {
		bucket = sa.Annotations[backupBucketAnnotation]
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	if bucket == "" && gitea.Status.Backup != nil {
		bucket = gitea.Status.Backup.Bucket
	}
	who, managed := backupPrincipal(gitea, ba)
	if bucket == "" || !managed {
		return nil
	}
	return ba.RevokeBackup(who, bucket)
}

// scheduleBackups runs the forge's series of scheduled Backups: the
// regular one, to the backup bucket, and the offsite one, with
// spec.backup.offsite. For each it creates the Backup due on its schedule,
// deletes scheduled Backups past its keep, and reports its latest completed
// Backup. It returns how long until the next scheduled run, or zero.
func (r *ForgeReconciler) scheduleBackups(ctx context.Context, gitea *hyperv1.Forge) (time.Duration, error) {
	if gitea.Spec.Backup == nil || gitea.Status.Backup == nil || gitea.Status.Backup.Bucket == "" {
		return 0, nil
	}
	backups, err := r.instanceBackups(ctx, gitea)
	if err != nil {
		return 0, err
	}
	status := gitea.Status.Backup.DeepCopy()
	spec := gitea.Spec.Backup
	regular := backupSeries{schedule: spec.Schedule, keep: spec.Keep, field: "spec.backup.schedule"}
	requeue, valid, err := r.runSeries(ctx, gitea, backups, regular, &status.LastScheduleTime)
	if err != nil {
		return 0, err
	}
	status.LastSuccessfulBackup, status.LastSuccessfulTime = latestCompleted(backups, false)
	scheduled := []string{}
	if spec.Schedule != "" {
		scheduled = append(scheduled, "backups run on "+spec.Schedule)
	}
	if spec.Offsite != nil && status.Offsite != nil && status.Offsite.Bucket != "" {
		offsite := backupSeries{
			offsite: true, schedule: orDefault(spec.Offsite.Schedule, spec.Schedule),
			keep: spec.Offsite.Keep, field: "spec.backup.offsite.schedule",
		}
		in, ok, err := r.runSeries(ctx, gitea, backups, offsite, &status.Offsite.LastScheduleTime)
		if err != nil {
			return 0, err
		}
		valid = valid && ok
		requeue = minNonZero(requeue, in)
		status.Offsite.LastSuccessfulBackup, status.Offsite.LastSuccessfulTime = latestCompleted(backups, true)
		if offsite.schedule != "" {
			scheduled = append(scheduled, "offsite backups on "+offsite.schedule)
		}
	}
	if len(scheduled) > 0 && valid {
		markGitea(gitea, conditionBackupScheduled, metav1.ConditionTrue, "Scheduled", strings.Join(scheduled, "; "))
	}
	gitea.Status.Backup = status
	return requeue, nil
}

// backupSeries is one series of a forge's scheduled Backups.
type backupSeries struct {
	// offsite is set for the Backups written offsite.
	offsite  bool
	schedule string
	keep     int32
	// field is where schedule is set, for messages.
	field string
}

// runSeries prunes series' Backups past its keep and creates the one due
// since *last, recording it there. It returns how long until the next run,
// or zero when the series has no schedule or an invalid one, and false for
// an invalid one, which it reports.
func (r *ForgeReconciler) runSeries(ctx context.Context, gitea *hyperv1.Forge, backups []hyperv1.Backup,
	series backupSeries, last **metav1.Time) (time.Duration, bool, error) {
	if err := r.pruneBackups(ctx, gitea, backups, series); err != nil {
		return 0, true, err
	}
	if series.schedule == "" {
		return 0, true, nil
	}
	sched, err := parseSchedule(series.schedule)
	if err != nil {
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeWarning, "InvalidSchedule",
			"BackupSchedule", "%s %q: %v", series.field, series.schedule, err)
		markGitea(gitea, conditionBackupScheduled, metav1.ConditionFalse, "InvalidSchedule", series.field+": "+err.Error())
		return 0, false, nil
	}
	now := r.now()
	from := gitea.CreationTimestamp.Time
	if *last != nil {
		from = (*last).Time
	}
	if due := latestRun(sched, from, now); !due.IsZero() && !gitea.Spec.Backup.Suspend {
		if err := r.createScheduledBackup(ctx, gitea, due, series.offsite); err != nil {
			return 0, true, err
		}
		*last = &metav1.Time{Time: due}
	}
	return max(sched.Next(now).Sub(now), time.Second), true, nil
}

// latestRun returns the latest time sched was due after last and no later
// than now, or zero when none was. Only the latest of several missed runs is
// taken.
func latestRun(sched cron.Schedule, last, now time.Time) time.Time {
	var due time.Time
	for t, i := sched.Next(last), 0; !t.After(now); t, i = sched.Next(t), i+1 {
		due = t
		if i == maxMissedRuns {
			// A schedule this far behind (the operator was down, or the
			// schedule runs every minute) runs once, now.
			return now.Truncate(time.Minute)
		}
	}
	return due
}

func (r *ForgeReconciler) createScheduledBackup(ctx context.Context, gitea *hyperv1.Forge, due time.Time, offsite bool) error {
	name := gitea.Name + "-"
	if offsite {
		name += "offsite-"
	}
	backup := &hyperv1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			// Named for the run, so a retried reconcile finds it rather
			// than creating another.
			Name:      name + due.UTC().Format("20060102-1504"),
			Namespace: gitea.Namespace,
			Labels: map[string]string{
				backupInstanceLabel:  gitea.Name,
				backupScheduledLabel: labelTrue,
			},
		},
		Spec: hyperv1.BackupSpec{Instance: hyperv1.InstanceType{Name: gitea.Name}, Offsite: offsite},
	}
	// Backups aren't owned by the Gitea: deleting the instance mustn't
	// delete its backups.
	if err := r.Create(ctx, backup); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	r.Recorder.Eventf(gitea, backup, corev1.EventTypeNormal, "Creating",
		"BackupCreate", "Scheduled backup %s created", backup.Name)
	return nil
}

// instanceBackups lists the Backups of gitea, newest first.
func (r *ForgeReconciler) instanceBackups(ctx context.Context, gitea *hyperv1.Forge) ([]hyperv1.Backup, error) {
	list := &hyperv1.BackupList{}
	if err := r.List(ctx, list, client.InNamespace(gitea.Namespace)); err != nil {
		return nil, err
	}
	var out []hyperv1.Backup
	for _, b := range list.Items {
		if b.Spec.Instance.Name == gitea.Name && (b.Spec.Instance.Namespace == "" || b.Spec.Instance.Namespace == gitea.Namespace) {
			out = append(out, b)
		}
	}
	// Creation times have one-second resolution; scheduled Backups are named
	// for their run, so the name orders those created in the same second.
	slices.SortFunc(out, func(a, b hyperv1.Backup) int {
		if c := b.CreationTimestamp.Compare(a.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(b.Name, a.Name)
	})
	return out, nil
}

// pruneBackups deletes the scheduled Backups that finished before the
// keep-th newest completed scheduled one. Deleting a Backup deletes its
// files. Backups still pending or running, and Backups created by hand, are
// left alone.
func (r *ForgeReconciler) pruneBackups(ctx context.Context, gitea *hyperv1.Forge, backups []hyperv1.Backup, series backupSeries) error {
	keep := int(series.keep)
	if keep < 1 {
		keep = 7
	}
	completed := 0
	for i := range backups {
		b := &backups[i]
		if b.Labels[backupScheduledLabel] != labelTrue || b.Spec.Offsite != series.offsite || !b.DeletionTimestamp.IsZero() {
			continue
		}
		switch b.Status.Phase {
		case hyperv1.BackupCompleted:
			completed++
			if completed <= keep {
				continue
			}
		case hyperv1.BackupFailed:
			if completed < keep {
				continue
			}
		default:
			continue
		}
		if err := r.Delete(ctx, b); client.IgnoreNotFound(err) != nil {
			return err
		}
		r.Recorder.Eventf(gitea, b, corev1.EventTypeNormal, "Deleting",
			"BackupPrune", "Backup %s deleted: keep is %d", b.Name, keep)
	}
	return nil
}

func latestCompleted(backups []hyperv1.Backup, offsite bool) (string, *metav1.Time) {
	for _, b := range backups {
		if b.Status.Phase == hyperv1.BackupCompleted && b.Spec.Offsite == offsite && b.DeletionTimestamp.IsZero() {
			return b.Name, b.Status.CompletedAt
		}
	}
	return "", nil
}

// minNonZero returns the shorter of two requeue delays, where zero means none.
func minNonZero(a, b time.Duration) time.Duration {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	}
	return min(a, b)
}

// parseSchedule parses a cron expression in UTC, or in the zone it names
// with CRON_TZ= or TZ=. The cron package otherwise uses the operator's local
// zone, which would make the schedule depend on where the operator runs.
func parseSchedule(spec string) (cron.Schedule, error) {
	if !strings.HasPrefix(spec, "CRON_TZ=") && !strings.HasPrefix(spec, "TZ=") {
		spec = "CRON_TZ=UTC " + spec
	}
	return cron.ParseStandard(spec)
}
