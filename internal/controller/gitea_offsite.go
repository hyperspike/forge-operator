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
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

// Keys of the <name>-offsite-key Secret: the key of the forge's identity in
// the offsite provider, which anvil writes offsite backups with and the
// restore container reads a backup from that provider with, and what it's
// granted. The forge's own storage credentials can't reach another
// provider.
const (
	offsiteAccessKey        = "access"
	offsiteSecretKey        = "secret"
	offsitePreviousKey      = "previous"
	offsiteRotatedKey       = "rotated"
	offsiteTypeKey          = "type"
	offsiteRegionKey        = "region"
	offsiteBackupBucketKey  = "backup-bucket"
	offsiteRestoreBucketKey = "restore-bucket"
)

func offsiteKeySecret(gitea *hyperv1.Forge) string { return gitea.Name + "-offsite-key" }

// offsiteUserName is the forge's identity in the offsite provider.
func offsiteUserName(gitea *hyperv1.Forge) string {
	full := objectPrefix(gitea) + "-" + gitea.Name + "-" + gitea.Namespace + "-offsite"
	if iamUserNameRE.MatchString(full) {
		return full
	}
	return hashedName(full, 64)
}

// offsiteRestore is the B2 backup a forge restores from with the offsite
// identity, when its own storage is in another provider: a backup its own
// credentials can't read. Nil when there's none.
func (r *ForgeReconciler) offsiteRestore(ctx context.Context, gitea *hyperv1.Forge) (*hyperv1.BackupDestination, error) {
	if !restoring(gitea) {
		return nil, nil
	}
	src, err := r.restoreSource(ctx, gitea)
	if err != nil {
		return nil, err
	}
	if !restoresOffsite(gitea, src) {
		return nil, nil
	}
	return src, nil
}

// restoresOffsite reports whether src is read with the offsite identity.
func restoresOffsite(gitea *hyperv1.Forge, src *hyperv1.BackupDestination) bool {
	return src != nil && src.Type == B2 && objectStorageType(gitea) != B2
}

// upsertOffsite keeps the forge's identity in the offsite provider while
// it's needed, for spec.backup.offsite or a restore from a B2 backup into
// storage elsewhere: it creates the offsite backup bucket, grants the
// identity that bucket to write, or the restore source to read, keeps its
// key in the <name>-offsite-key Secret and rotates it every keyRotation.
// When it's no longer needed the identity and Secret go; the bucket and its
// backups are kept. It returns when the key next needs rotating.
func (r *ForgeReconciler) upsertOffsite(ctx context.Context, gitea *hyperv1.Forge) (time.Duration, error) {
	var offsite *hyperv1.OffsiteBackupSpec
	if gitea.Spec.Backup != nil {
		offsite = gitea.Spec.Backup.Offsite
	}
	restore, err := r.offsiteRestore(ctx, gitea)
	if err != nil {
		if _, ok := err.(*restoreError); ok {
			// upsertRestoreAccess reports why the restore can't start;
			// what's granted is left as it is until it can.
			return 0, nil
		}
		return 0, err
	}
	scrt := &corev1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Name: offsiteKeySecret(gitea), Namespace: gitea.Namespace}, scrt)
	if err != nil && !apierrors.IsNotFound(err) {
		return 0, err
	}
	exists := err == nil
	if offsite == nil && restore == nil {
		if gitea.Status.Backup != nil {
			gitea.Status.Backup.Offsite = nil
		}
		if !exists {
			return 0, nil
		}
		return 0, r.deleteOffsite(ctx, gitea, scrt)
	}

	opts := &hclient.ObjectOpts{CloudProvider: B2, NamePrefix: objectPrefix(gitea)}
	if offsite != nil {
		opts.Region = offsite.Region
	} else {
		opts.Region = restore.Region
	}
	c, err := r.objectClient(ctx, opts)
	if err != nil {
		return 0, fmt.Errorf("offsite storage: %w", err)
	}
	users, ok := c.(hclient.Users)
	ba, ok2 := c.(hclient.BackupAccess)
	if !ok || !ok2 {
		return 0, fmt.Errorf("%s can't hold offsite backups", c.Provider())
	}
	user := offsiteUserName(gitea)
	who := hclient.Principal{User: user}
	data := map[string]string{}
	for k, v := range scrt.Data {
		data[k] = string(v)
	}

	var backupBucket, restoreBucket string
	if offsite != nil {
		backupBucket = backupBucketName(gitea)
	}
	if restore != nil {
		restoreBucket = restore.Bucket
	}
	if data[offsiteBackupBucketKey] != backupBucket || data[offsiteRestoreBucketKey] != restoreBucket ||
		data[offsiteRegionKey] != opts.Region || data[offsiteAccessKey] == "" {
		if err := users.EnsureUser(user); err != nil {
			return 0, fmt.Errorf("offsite user: %w", err)
		}
		if err := r.grantOffsite(ctx, gitea, c, ba, who, backupBucket, restoreBucket, data); err != nil {
			return 0, err
		}
		data[offsiteTypeKey], data[offsiteRegionKey] = B2, opts.Region
		data[offsiteBackupBucketKey], data[offsiteRestoreBucketKey] = backupBucket, restoreBucket
	}
	requeue, err := r.rotateOffsiteKey(gitea, c, user, data)
	if err != nil {
		return 0, err
	}
	if err := r.upsertSecret(ctx, gitea, offsiteKeySecret(gitea), data, false); err != nil {
		return 0, err
	}
	if backupBucket != "" {
		if gitea.Status.Backup == nil {
			gitea.Status.Backup = &hyperv1.GiteaBackupStatus{}
		}
		if gitea.Status.Backup.Offsite == nil {
			gitea.Status.Backup.Offsite = &hyperv1.GiteaOffsiteBackupStatus{}
		}
		gitea.Status.Backup.Offsite.Bucket = backupBucket
	} else if gitea.Status.Backup != nil {
		gitea.Status.Backup.Offsite = nil
	}
	return requeue, nil
}

// grantOffsite creates the offsite backup bucket and grants who it, or the
// restore source, revoking what data says was granted and is no longer
// wanted.
func (r *ForgeReconciler) grantOffsite(ctx context.Context, gitea *hyperv1.Forge, c hclient.ObjectClient, ba hclient.BackupAccess,
	who hclient.Principal, backupBucket, restoreBucket string, data map[string]string) error {
	if backupBucket != "" {
		buckets, err := c.ListBuckets()
		if err != nil {
			return err
		}
		if !slices.Contains(buckets, backupBucket) {
			log.FromContext(ctx).Info("creating offsite backup bucket", "bucket", backupBucket)
			if err := c.CreateBucket(backupBucket); err != nil {
				return fmt.Errorf("create offsite backup bucket: %w", err)
			}
			r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Creating",
				"OffsiteBucketCreate", "Offsite backup bucket %s created", backupBucket)
		}
		if err := ba.GrantBackup(who, backupBucket); err != nil {
			return fmt.Errorf("grant offsite backup access: %w", err)
		}
	} else if err := ba.RevokeBackup(who, data[offsiteBackupBucketKey]); err != nil {
		return fmt.Errorf("revoke offsite backup access: %w", err)
	}
	if restoreBucket != "" {
		if err := ba.GrantRestore(who, restoreBucket); err != nil {
			return fmt.Errorf("grant offsite restore access: %w", err)
		}
	} else if err := ba.RevokeRestore(who, data[offsiteRestoreBucketKey]); err != nil {
		return fmt.Errorf("revoke offsite restore access: %w", err)
	}
	return nil
}

// rotateOffsiteKey makes the offsite identity's first key, replaces it every
// keyRotation and deletes the replaced one keyGrace later, so a backup
// that started on it can finish. anvil and the restore container read the
// Secret when they start, so they need no roll. It returns when to come
// back.
func (r *ForgeReconciler) rotateOffsiteKey(gitea *hyperv1.Forge, c hclient.ObjectClient, user string, data map[string]string) (time.Duration, error) {
	now := r.now().UTC()
	rotated := parseTime(data[offsiteRotatedKey], time.Time{})
	if prev := data[offsitePreviousKey]; prev != "" && now.Sub(rotated) >= keyGrace {
		if err := c.DeleteKey(user, prev); err != nil {
			return 0, fmt.Errorf("delete the replaced offsite key: %w", err)
		}
		delete(data, offsitePreviousKey)
	}
	current := data[offsiteAccessKey]
	if current != "" && now.Sub(rotated) < keyRotation {
		next := rotated.Add(keyRotation)
		if data[offsitePreviousKey] != "" {
			next = rotated.Add(keyGrace)
		}
		return max(next.Sub(now), time.Second), nil
	}
	access, secret, err := c.NewKey(user, current)
	if err != nil {
		return 0, fmt.Errorf("offsite key: %w", err)
	}
	if current != "" {
		data[offsitePreviousKey] = current
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Rotating",
			"OffsiteKeyRotate", "Offsite key of %s replaced", user)
	}
	data[offsiteAccessKey], data[offsiteSecretKey] = access, secret
	data[offsiteRotatedKey] = now.Format(time.RFC3339)
	if current != "" {
		return keyGrace, nil
	}
	return keyRotation, nil
}

// deleteOffsite deletes the forge's offsite identity, with its keys and
// grants, and the Secret holding its key. The offsite bucket is kept.
func (r *ForgeReconciler) deleteOffsite(ctx context.Context, gitea *hyperv1.Forge, scrt *corev1.Secret) error {
	region := string(scrt.Data[offsiteRegionKey])
	if region != "" {
		c, err := r.objectClient(ctx, &hclient.ObjectOpts{
			CloudProvider: string(scrt.Data[offsiteTypeKey]), Region: region, NamePrefix: objectPrefix(gitea),
		})
		if err != nil {
			return fmt.Errorf("offsite storage: %w", err)
		}
		user := offsiteUserName(gitea)
		if err := c.DeleteUser(user); err != nil {
			return fmt.Errorf("delete offsite user: %w", err)
		}
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Deleting",
			"OffsiteUserDelete", "Offsite user %s deleted; its backups are kept", user)
	}
	return client.IgnoreNotFound(r.Delete(ctx, scrt))
}

// cleanupOffsite deletes the offsite identity of a forge being deleted.
func (r *ForgeReconciler) cleanupOffsite(ctx context.Context, gitea *hyperv1.Forge) error {
	scrt := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: offsiteKeySecret(gitea), Namespace: gitea.Namespace}, scrt)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return r.deleteOffsite(ctx, gitea, scrt)
}
