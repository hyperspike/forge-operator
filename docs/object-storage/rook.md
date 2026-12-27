# Object storage on Rook (Ceph RADOS Gateway)

```yaml
spec:
  objectStorage:
    type: rook
    storageClassName: rook-ceph-bucket   # a StorageClass of Rook's bucket provisioner
```

`type: rook` puts the forge's data in a bucket on a Ceph object store that
[Rook](https://rook.io) runs in the cluster. It works with Gitea and
Forgejo. There's no cloud identity to set up: the operator asks Rook for the
bucket with an `ObjectBucketClaim`, and Rook makes the bucket and a gateway
user that owns it.

You need:

- Rook with a `CephObjectStore`, and a StorageClass whose provisioner is
  Rook's bucket provisioner, `<rook namespace>.ceph.rook.io/bucket`. See
  Rook's [bucket claim
  guide](https://rook.io/docs/rook/latest/Storage-Configuration/Object-Storage-RGW/ceph-object-bucket-claim/).
  The Forge reports `ObjectBucketClaimMissing` in `Ready` until the
  `ObjectBucketClaim` CRD is installed.
- For backups, the operator to know its namespace. It reads it from its
  ServiceAccount's token mount, or `POD_NAMESPACE` when that's set; outside
  a cluster, set `POD_NAMESPACE`.

`storageClassName` can't be changed once set, and `endpoint` and `kmsKey`
can't be set: the gateway's address comes from the claim, and encryption is
the object store's.

## What the operator creates

For each Forge, an `ObjectBucketClaim` in the Forge's namespace, named after
the bucket, `forge-operator-<name>-<namespace>-<host>` (shortened with a
hash when that isn't a valid bucket name):

```yaml
apiVersion: objectbucket.io/v1alpha1
kind: ObjectBucketClaim
metadata:
  name: forge-operator-git-default-git.example.com
spec:
  bucketName: forge-operator-git-default-git.example.com
  storageClassName: rook-ceph-bucket
```

The Forge owns the claim, and `Ready` is False with reason
`ObjectBucketPending` until Rook binds it. Rook then writes a ConfigMap and a
Secret of the claim's name: the gateway's host, port and region, and the
gateway user's keys. The operator gives those to the forge, and as the
bucket's owner turns on versioning and sets the lifecycle rules S3 and GCS
buckets get: deleted and overwritten objects are kept for 30 days
(repository archives for 1), and unfinished uploads are cleaned up after 7.

Unlike on the clouds:

- **Keys aren't rotated.** They're the gateway user's, and Rook keeps them
  for the life of the claim.
- **Encryption** is the object store's: set up Ceph's server-side
  encryption, or encrypt the OSDs, in Rook.
- **TLS** is used when Rook gives the gateway's port as 443, which it does
  when the object store has no plain HTTP port. The certificate must be one
  the operator and the forge trust. Otherwise the forge talks to the
  gateway over plain HTTP inside the cluster.
- **Deleting the Forge** deletes its claim, and the StorageClass's
  `reclaimPolicy` decides what happens to the bucket: `Delete` removes it
  with everything in it, `Retain` keeps it.

## Backups and restores

With `spec.backup`, the backup bucket, `forge-operator-backup-<name>-<namespace>-<uid>`,
is claimed the same way, but in the **operator's** namespace, and the Forge
doesn't own the claim, so the bucket outlives it. The forge's
ServiceAccount can read the Secrets of its own namespace, for `Auth` client
secrets, and so could read the owner keys of a claim there; in the
operator's namespace it can't.

The operator, as the backup bucket's owner, sets a bucket policy that lets
the forge's gateway user list, read and write the bucket, but not delete
from it, so a compromised forge can't destroy its own backups. The operator
deletes expired backups with the owner's keys. Restoring works the same way:
the bucket of the backup a new Forge restores from gets a statement letting
the new Forge's gateway user list and read it, removed once the restore is
done. Each Forge's statements are its own, so a bucket another Forge is
still writing backups to can be restored from.

A restore needs the backup's bucket to be on the same Ceph object store,
with its claim in the operator's namespace; the claim of a Forge's backup
bucket already is. `spec.restore.source` takes a backup's
`status.destination`, with `type: rook` and the gateway's host and port as
`endpoint`.

Backups on the same Ceph cluster as the forge go down with it, so add
[offsite backups](../gitea/backup-restore.md#offsite-backups) to Backblaze
B2 as well.
