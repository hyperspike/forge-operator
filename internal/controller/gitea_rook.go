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
	"errors"
	"fmt"
	"net"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

// Rook is the object storage type of a Ceph RADOS Gateway bucket, claimed
// through an ObjectBucketClaim. Rook's bucket provisioner makes the bucket
// and a gateway user owning it, and writes the user's keys to a Secret and
// the gateway's address to a ConfigMap, both named for the claim.
const Rook = "rook"

const (
	kindOBC = "obc"

	reasonObjectBucketClaimMissing = "ObjectBucketClaimMissing"
	reasonObjectBucketPending      = "ObjectBucketPending"

	// The keys of a claim's ConfigMap and Secret.
	obcHostKey      = "BUCKET_HOST"
	obcPortKey      = "BUCKET_PORT"
	obcRegionKey    = "BUCKET_REGION"
	obcAccessKeyKey = "AWS_ACCESS_KEY_ID"
	obcSecretKeyKey = "AWS_SECRET_ACCESS_KEY" // #nosec G101 -- a Secret key name, not a credential
	obcBound        = "Bound"

	// Annotations on a claim: the BucketConfigVersion its bucket was
	// secured to, and the gateway user its keys belong to.
	rookConfigAnnotation = "hyperspike.io/bucket-config-version"
	rookUserAnnotation   = "hyperspike.io/rgw-user"
)

var obcGVK = schema.GroupVersionKind{Group: "objectbucket.io", Version: "v1alpha1", Kind: "ObjectBucketClaim"}

// The operator claims buckets, and reads what Rook writes for the claims.
// +kubebuilder:rbac:groups=objectbucket.io,resources=objectbucketclaims,verbs=get;list;watch;create;update;patch;delete

// errClaimPending is a claim Rook hasn't bound to a bucket yet. The claim is
// watched, so the Gitea is reconciled again once it is.
var errClaimPending = errors.New("ObjectBucketClaim isn't bound yet")

func newClaim() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(obcGVK)
	return u
}

func newClaimList() *unstructured.UnstructuredList {
	u := &unstructured.UnstructuredList{}
	u.SetGroupVersionKind(obcGVK.GroupVersion().WithKind(obcGVK.Kind + "List"))
	return u
}

func (r *ForgeReconciler) newRGW(ctx context.Context, opts hclient.RGWOpts) hclient.RGW {
	if r.NewRGW != nil {
		return r.NewRGW(ctx, opts)
	}
	return hclient.NewRGW(ctx, opts)
}

// rookClaim is a bucket claim with what Rook wrote for it.
type rookClaim struct {
	claim *unstructured.Unstructured
	opts  hclient.RGWOpts
}

// readClaim reads the claim of bucket (claims are named for their bucket),
// and, once Rook has bound it, its ConfigMap and Secret. It returns
// errClaimPending until then, and a NotFound error without a claim.
func readClaim(ctx context.Context, c client.Reader, namespace, bucket string) (*rookClaim, error) {
	claim := newClaim()
	if err := c.Get(ctx, types.NamespacedName{Name: bucket, Namespace: namespace}, claim); err != nil {
		return nil, err
	}
	rc := &rookClaim{claim: claim}
	if phase, _, _ := unstructured.NestedString(claim.Object, "status", "phase"); phase != obcBound {
		return rc, fmt.Errorf("%w: %s is %s", errClaimPending, bucket, orDefault(phase, "new"))
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: bucket, Namespace: namespace}, cm); err != nil {
		return rc, fmt.Errorf("ObjectBucketClaim %s's ConfigMap: %w", bucket, err)
	}
	scrt := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: bucket, Namespace: namespace}, scrt); err != nil {
		return rc, fmt.Errorf("ObjectBucketClaim %s's Secret: %w", bucket, err)
	}
	host, port := cm.Data[obcHostKey], cm.Data[obcPortKey]
	access, secret := string(scrt.Data[obcAccessKeyKey]), string(scrt.Data[obcSecretKeyKey])
	if host == "" || access == "" || secret == "" {
		return rc, fmt.Errorf("ObjectBucketClaim %s: its ConfigMap has no %s, or its Secret no keys", bucket, obcHostKey)
	}
	endpoint := host
	if port != "" {
		endpoint = net.JoinHostPort(host, port)
	}
	rc.opts = hclient.RGWOpts{
		Endpoint: endpoint,
		// Rook gives the gateway's TLS port only when the object store has
		// no plain one.
		TLS:       port == "443",
		Region:    cm.Data[obcRegionKey],
		AccessKey: access,
		SecretKey: secret,
	}
	return rc, nil
}

// upsertClaim creates the claim of bucket in namespace. The Gitea's own
// bucket's claim, in its namespace, is owned by it. A backup bucket's
// claim, in the operator's namespace, isn't, so it outlives the Gitea like
// the backups in it. An existing claim is left as it is: a claim's spec
// can't change once Rook has bound it.
func (r *ForgeReconciler) upsertClaim(ctx context.Context, gitea *hyperv1.Forge, namespace, bucket string) error {
	claim := newClaim()
	err := r.Get(ctx, types.NamespacedName{Name: bucket, Namespace: namespace}, claim)
	if err == nil {
		// A claim of the name that someone else made would hand Gitea
		// their bucket.
		l := claim.GetLabels()
		if l[instanceLabel] != gitea.Name || (l[instanceNamespaceLabel] != "" && l[instanceNamespaceLabel] != gitea.Namespace) {
			return fmt.Errorf("ObjectBucketClaim %s/%s exists and wasn't made for this Gitea", namespace, bucket)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	claim = newClaim()
	claim.SetName(bucket)
	claim.SetNamespace(namespace)
	l := labels(gitea.Name)
	l[instanceLabel] = gitea.Name
	l[instanceNamespaceLabel] = gitea.Namespace
	claim.SetLabels(l)
	claim.Object["spec"] = map[string]any{
		"bucketName":       bucket,
		"storageClassName": gitea.Spec.ObjectStorage.StorageClassName,
	}
	if namespace == gitea.Namespace {
		if err := controllerutil.SetControllerReference(gitea, claim, r.Scheme); err != nil {
			return err
		}
	}
	r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Creating",
		"ObjectBucketClaimCreate", "ObjectBucketClaim %s/%s is being created", namespace, bucket)
	return r.Create(ctx, claim)
}

// secureClaim brings the claim's bucket to BucketConfigVersion, once.
func (r *ForgeReconciler) secureClaim(ctx context.Context, rc *rookClaim, c hclient.RGW) error {
	if rc.claim.GetAnnotations()[rookConfigAnnotation] == hclient.BucketConfigVersion {
		return nil
	}
	if err := c.Secure(rc.claim.GetName()); err != nil {
		return fmt.Errorf("secure bucket %s: %w", rc.claim.GetName(), err)
	}
	return r.annotateClaim(ctx, rc, rookConfigAnnotation, hclient.BucketConfigVersion)
}

func (r *ForgeReconciler) annotateClaim(ctx context.Context, rc *rookClaim, key, value string) error {
	base := rc.claim.DeepCopy()
	a := rc.claim.GetAnnotations()
	if a == nil {
		a = map[string]string{}
	}
	a[key] = value
	rc.claim.SetAnnotations(a)
	return r.Patch(ctx, rc.claim, client.MergeFrom(base))
}

// claimUser is the gateway user that owns the claim's bucket, recorded on
// the claim the first time it's asked.
func (r *ForgeReconciler) claimUser(ctx context.Context, rc *rookClaim, c hclient.RGW) (string, error) {
	if u := rc.claim.GetAnnotations()[rookUserAnnotation]; u != "" {
		return u, nil
	}
	u, err := c.Owner()
	if err != nil {
		return "", fmt.Errorf("gateway user of %s: %w", rc.claim.GetName(), err)
	}
	return u, r.annotateClaim(ctx, rc, rookUserAnnotation, u)
}

// upsertRookObject claims the Gitea's bucket and returns the keys of the
// gateway user Rook made for it. Backups and restores go through the same
// paths as on the clouds, with rookObjects granting the backup buckets.
func (r *ForgeReconciler) upsertRookObject(ctx context.Context, gitea *hyperv1.Forge) (objectAccess, error) {
	recordPrefix := gitea.Annotations[objectPrefixAnnotation] == ""
	if recordPrefix {
		setObjectPrefix(gitea, objectPrefix(gitea))
	}
	bucket := objectBucketName(gitea)
	if err := r.upsertClaim(ctx, gitea, gitea.Namespace, bucket); err != nil {
		return objectAccess{}, fmt.Errorf("claim bucket: %w", err)
	}
	// The finalizer goes on with the claim, so deleting the Gitea revokes
	// its grants on backup buckets before its gateway user goes.
	if err := r.recordObjectFinalizer(ctx, gitea, recordPrefix); err != nil {
		return objectAccess{}, err
	}
	rc, err := readClaim(ctx, r.Client, gitea.Namespace, bucket)
	if errors.Is(err, errClaimPending) {
		return objectAccess{pending: err.Error()}, nil
	}
	if err != nil {
		return objectAccess{}, err
	}
	own := r.newRGW(ctx, rc.opts)
	if err := r.secureClaim(ctx, rc, own); err != nil {
		return objectAccess{}, err
	}
	user, err := r.claimUser(ctx, rc, own)
	if err != nil {
		return objectAccess{}, err
	}
	objects, err := r.rookObjects(ctx, gitea, user)
	if err != nil {
		return objectAccess{}, err
	}
	claims, err := objects.ListBuckets()
	if err != nil {
		return objectAccess{}, err
	}
	for _, step := range []struct {
		what string
		run  func() error
	}{
		{"set up backup storage", func() error { return r.upsertBackupStorage(ctx, gitea, objects, claims) }},
		{"set up restore access", func() error { return r.upsertRestoreAccess(ctx, gitea, objects) }},
	} {
		if err := step.run(); errors.Is(err, errClaimPending) {
			return objectAccess{pending: err.Error()}, nil
		} else if err != nil {
			log.FromContext(ctx).Error(err, "failed to "+step.what)
			return objectAccess{}, err
		}
	}
	return objectAccess{
		access:   rc.opts.AccessKey,
		secret:   rc.opts.SecretKey,
		endpoint: rc.opts.Endpoint,
		region:   rc.opts.Region,
		insecure: !rc.opts.TLS,
	}, nil
}

// deleteRookObject revokes the Gitea's grants on backup buckets and deletes
// its bucket's claim. The StorageClass's reclaimPolicy decides whether Rook
// deletes the bucket, and the gateway user with it.
func (r *ForgeReconciler) deleteRookObject(ctx context.Context, gitea *hyperv1.Forge) error {
	bucket := objectBucketName(gitea)
	rc, err := readClaim(ctx, r.Client, gitea.Namespace, bucket)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		// Without the claim, or Rook's CRD, there's nothing left to delete.
		return nil
	}
	user := ""
	if rc != nil {
		user = rc.claim.GetAnnotations()[rookUserAnnotation]
	}
	if user != "" && r.OperatorNamespace != "" {
		objects, err := r.rookObjects(ctx, gitea, user)
		if err != nil {
			return err
		}
		if err := r.revokeBackupStorage(ctx, gitea, objects); err != nil {
			return fmt.Errorf("revoke backup access: %w", err)
		}
		if err := r.revokeRestoreAccess(ctx, gitea, objects); err != nil {
			return fmt.Errorf("revoke restore access: %w", err)
		}
	} else if err != nil && !errors.Is(err, errClaimPending) {
		return err
	}
	return client.IgnoreNotFound(r.Delete(ctx, rc.claim))
}

// rookObjects is the ObjectClient and BackupAccess of a rook Gitea, for the
// backup and restore paths the clouds share. Its buckets are the backup
// buckets claimed in the operator's namespace (namespace), where the Gitea's
// ServiceAccount, which reads its own namespace's Secrets, can't reach their
// owners' keys. Each grant reaches a bucket as its owner, through the
// bucket's claim, and gives the Gitea's gateway user (user, which Principal
// names) statements in the bucket's policy.
type rookObjects struct {
	r         *ForgeReconciler
	ctx       context.Context
	gitea     *hyperv1.Forge
	namespace string
	user      string
}

func (r *ForgeReconciler) rookObjects(ctx context.Context, gitea *hyperv1.Forge, user string) (*rookObjects, error) {
	if r.OperatorNamespace == "" && (gitea.Spec.Backup != nil || gitea.Spec.Restore != nil) {
		return nil, errors.New("rook backups are claimed in the operator's namespace, and the operator doesn't know it: set POD_NAMESPACE")
	}
	return &rookObjects{r: r, ctx: ctx, gitea: gitea, namespace: r.OperatorNamespace, user: user}, nil
}

var _ hclient.BackupAccess = (*rookObjects)(nil)

func (o *rookObjects) Auth(*hclient.ObjectOpts) error { return nil }
func (o *rookObjects) Provider() string               { return Rook }

// ListBuckets lists the buckets of the claims in the operator's namespace.
func (o *rookObjects) ListBuckets() ([]string, error) {
	list := newClaimList()
	if err := o.r.List(o.ctx, list, client.InNamespace(o.namespace)); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(list.Items))
	for _, c := range list.Items {
		names = append(names, c.GetName())
	}
	return names, nil
}

// CreateBucket claims a backup bucket. upsertBackupStorage only creates
// those; the Gitea's own bucket is claimed by upsertRookObject.
func (o *rookObjects) CreateBucket(bucket string) error {
	return o.r.upsertClaim(o.ctx, o.gitea, o.namespace, bucket)
}

func (o *rookObjects) DeleteBucket(string) error {
	return errors.New("rook buckets are deleted with their claims")
}
func (o *rookObjects) Credentials(string, string) (string, string, error) {
	return "", "", errors.New("rook keys come from the bucket's claim")
}
func (o *rookObjects) NewKey(string, string) (string, string, error) {
	return "", "", errors.New("rook keys aren't rotated by the operator")
}
func (o *rookObjects) DeleteKey(string, string) error { return nil }
func (o *rookObjects) DeleteUser(string) error        { return nil }

// owner returns a client acting as the owner of bucket, or nil when its
// claim is gone, in which case there's nothing to grant or revoke on it.
func (o *rookObjects) owner(bucket string) (hclient.RGW, *rookClaim, error) {
	rc, err := readClaim(o.ctx, o.r.Client, o.namespace, bucket)
	if apierrors.IsNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return o.r.newRGW(o.ctx, rc.opts), rc, nil
}

func (o *rookObjects) grant(bucket string, access hclient.RGWAccess) error {
	c, rc, err := o.owner(bucket)
	if err != nil && (access != hclient.RGWNone || !errors.Is(err, errClaimPending)) {
		return err
	}
	if c == nil {
		if access == hclient.RGWNone {
			return nil
		}
		return fmt.Errorf("ObjectBucketClaim %s not found in %s", bucket, o.namespace)
	}
	if access != hclient.RGWNone {
		if err := o.r.secureClaim(o.ctx, rc, c); err != nil {
			return err
		}
	}
	return c.Grant(bucket, o.user, access)
}

// Principal names the Gitea's gateway user, so a claim made again, with a
// new user, is granted again.
func (o *rookObjects) Principal() hclient.Principal { return hclient.Principal{User: o.user} }

func (o *rookObjects) GrantBackup(_ hclient.Principal, bucket string) error {
	return o.grant(bucket, hclient.RGWBackup)
}

func (o *rookObjects) RevokeBackup(_ hclient.Principal, bucket string) error {
	return o.grant(bucket, hclient.RGWNone)
}

func (o *rookObjects) GrantRestore(_ hclient.Principal, bucket string) error {
	return o.grant(bucket, hclient.RGWRestore)
}

func (o *rookObjects) RevokeRestore(_ hclient.Principal, bucket string) error {
	return o.grant(bucket, hclient.RGWNone)
}

func (o *rookObjects) DeletePrefix(bucket, prefix string) error {
	c, _, err := o.owner(bucket)
	if err != nil || c == nil {
		return err
	}
	return c.DeletePrefix(bucket, prefix)
}

// claimsToGitea maps a claim to the Gitea it was made for: the Gitea's own
// bucket's, which it controls, and its backup bucket's, in the operator's
// namespace, which it doesn't.
func claimsToGitea() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		return claimGitea(obj)
	})
}

func claimGitea(obj client.Object) []reconcile.Request {
	name, namespace := obj.GetLabels()[instanceLabel], obj.GetLabels()[instanceNamespaceLabel]
	if name == "" {
		return nil
	}
	if namespace == "" {
		namespace = obj.GetNamespace()
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}}}
}
