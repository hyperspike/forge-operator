# Backup and restore

Backups need [object storage](../object-storage/README.md) of type `s3`,
`gcs`, `azure`, `rook` or `b2`: they go to a second bucket in the same cloud,
Ceph object store or B2 account, which outlives the instance. On Rook the backup bucket is
claimed in the operator's namespace and granted through a bucket policy; see
[Rook](../object-storage/rook.md#backups-and-restores). [Offsite
backups](#offsite-backups) add a second series in Backblaze B2.

![The operator creates Backups on schedule, anvil writes them to the backup bucket, and a new Gitea's restore init container reads them back](../img/backup-restore.png)

## Turning backups on

```yaml
spec:
  objectStorage:
    type: s3
    region: us-east-2
  backup:
    schedule: "0 3 * * *"   # cron, UTC unless prefixed CRON_TZ=<zone>
    keep: 7                  # scheduled backups to keep; default 7
    # suspend: true          # stop scheduling, keep what exists
```

The operator creates the backup bucket
`forge-operator-backup-<name>-<namespace>-<uid>`, hardened like the
instance's (versioned for 30 days, encrypted with a customer-managed key,
public access blocked), and lets Gitea's identity list, read and write it but
**not delete** from it. A compromised Gitea can't destroy its own backups.

On each tick of `schedule` the operator creates a `Backup` named
`<name>-<YYYYMMDD>-<HHMM>`. Without a schedule (`backup: {}`), backups are
only taken when you create one, and before upgrades. The `BackupScheduled` condition is False with reason
`InvalidSchedule` if the cron expression doesn't parse.

## Offsite backups

Backups in the same provider or cluster as the forge go down with it.
`offsite` adds a second series of backups, written to
[Backblaze B2](../object-storage/b2.md) whatever the forge's own storage is:

```yaml
spec:
  objectStorage:
    type: rook
    storageClassName: rook-ceph-bucket
  backup:
    schedule: "0 3 * * *"
    keep: 7
    offsite:
      type: b2
      region: us-west-004    # your B2 account's region
      schedule: "0 4 * * 0"  # weekly; empty means backup.schedule
      keep: 4
```

- The operator needs its [B2 key](../object-storage/b2.md#the-operators-key).
  It creates the offsite bucket, `forge-operator-backup-<name>-<namespace>-<uid>`
  in the B2 account, and a B2 IAM user for the forge, `<prefix>-<name>-<namespace>-offsite`,
  that can list, read and write that bucket but not delete from it.
- The user's key is in the `<name>-offsite-key` Secret, which anvil reads
  when it writes an offsite backup. The operator replaces it every week and
  deletes the old one a day later, so a backup that started on it can finish.
- Offsite `Backup`s are named `<name>-offsite-<YYYYMMDD>-<HHMM>` and have
  `spec.offsite: true`. They're kept to `offsite.keep` apart from the regular
  ones, and `status.backup.offsite` reports the latest. `suspend` stops both
  series.
- An on-demand offsite backup is a `Backup` with `spec.offsite: true`.
- Removing `offsite`, or deleting the `Forge`, deletes the B2 user and the
  Secret. The offsite bucket and its backups are kept.
- `offsite.type` must differ from `objectStorage.type`: a forge on B2
  already backs up to B2.

## What a backup holds

anvil writes each backup from inside the forge pod, under
`<backup name>/` in the bucket:

| File | Holds |
|------|-------|
| `database.sql.gz` | every table, as `gitea dump` writes them |
| `data.tar.gz` | the data directory: `app.ini` (with `SECRET_KEY`), SSH host keys, JWT keys, `custom/` |
| `repos.tar.gz` | the repositories and wikis |
| `storage/<name>.tar.gz` | LFS, attachments, packages, avatars, Actions logs and artifacts |
| `manifest.json` | sizes and SHA-256s of the above, and the forge's image; written last |

That's what `gitea dump` and `forgejo dump` hold, plus the avatars and Actions
data the dump commands skip when they're in object storage. Logs, indexes,
sessions, queues and repository archives are left out; the forge rebuilds
them.

## An on-demand backup

The instance needs `spec.backup`, even if it's empty (`backup: {}`): it's what
creates the bucket. A `Backup` of an instance without it fails.

```yaml
apiVersion: hyperspike.io/v1
kind: Backup
metadata:
  name: before-upgrade
spec:
  instance:
    name: gitea
```

```sh
kubectl get backups
# NAME             INSTANCE  PHASE      SIZE        COMPLETED  AGE
# before-upgrade   gitea     Completed  1832749120  2m         3m
```

A `Backup` moves through `Pending` (destination chosen), `Running` (anvil
writing) and `Completed`, or `Failed` with `status.message` saying why.
`status.forge` records the image it was taken from, and
`status.destination` where its files are. The `Forge`'s `status.backup`
shows the bucket, the last scheduled time and the last successful backup.
With `spec.prometheus`, the operator and anvil export them as metrics, and
the `ForgeBackupLate` and `ForgeBackupFailed`
[alerts](monitoring.md#dashboards-and-alerts) catch a schedule whose backups
stop completing.

The operator takes one itself before rolling the forge onto a new release
(see [Upgrading](upgrading.md#the-pre-upgrade-backup)), but only with
`spec.backup` set.

## Retention

- The operator deletes scheduled `Backup`s past `keep`, counting completed
  ones, oldest first.
- `Backup`s you create yourself, and the pre-upgrade ones the operator
  creates, are never counted or deleted; delete them when you're done.
- Deleting a `Backup` deletes its files. The bucket keeps their versions for
  30 days, so a mistaken delete can be recovered from the cloud console.
- Deleting the `Forge` keeps the backup bucket and its `Backup`s, so you can
  restore from them.

## Restoring

A backup restores into a **new** `Forge` of the same forge (Gitea or
Forgejo), at the backup's version or newer:

```yaml
apiVersion: hyperspike.io/v1
kind: Forge
metadata:
  name: gitea-restored
spec:
  objectStorage:
    type: s3
    region: us-east-2
  restore:
    backup: before-upgrade
```

If the `Backup` is gone, for example in a new cluster, give its files'
location instead, as its `status.destination` was:

```yaml
  restore:
    source:
      type: s3
      region: us-east-2
      bucket: forge-operator-backup-gitea-default-0b9c4c6e8f6e
      path: before-upgrade/
```

`forge` in the backup's `manifest.json` is the image it was taken from, for
choosing `spec.image`. Backups taken before anvil recorded it don't have it.

The operator gives the new instance read access to the backup bucket and
runs anvil's `restore` init container before the forge first starts. It
restores the data directory, the repositories and the object stores, then
the database in one transaction, checking each file against the manifest.

The new instance keeps its own `app.ini` (its hostname, settings and object
storage), but takes the backup's `SECRET_KEY`, `INTERNAL_TOKEN` and JWT
secrets, which what it restores is encrypted and signed with. The forge then
migrates the database as usual if it's a newer version.

The `Restored` condition is False with reason `Restoring` while it runs, and
True once the pod is up; the read access and the init container are then
removed.

Constraints:

- `restore` can only be set when the `Forge` is created, and can't change.
  Removing it after the restore has no effect.
- anvil refuses to restore into a database that already has tables.
- The backup must be in the same cloud as the new instance's object storage;
  on Rook, the same Ceph object store, with its bucket's claim in the
  operator's namespace. A backup in B2, such as an offsite one, restores
  into any type: the operator creates the new instance's offsite B2 user,
  grants it read access to the backup's bucket, and gives the restore its key
  from `<name>-offsite-key`. Without `backup.offsite`, the user goes once the
  restore is done.

### Restoring in place

There's no in-place restore: restore into a new `Forge`, check it, then move
your hostname over (change `spec.ingress.host` on both) and delete the old
instance. Resources that name the old instance in `spec.instance` (`User`,
`Org`, `Auth`) need pointing at the new one; check they report `Ready`
before deleting the old instance.
