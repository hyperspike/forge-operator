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

package v1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HaganeSpec is the desired state of a Hagane install: Hagane, the gitdb
// it keeps its repositories in, their Postgres cluster and, when asked
// for, Valkey.
// +kubebuilder:validation:XValidation:rule="has(self.ingress) != has(self.gateway)",message="set exactly one of ingress and gateway"
// +kubebuilder:validation:XValidation:rule="!has(self.ingress) || (has(self.ingress.host) && size(self.ingress.host) > 0)",message="ingress needs a host"
// +kubebuilder:validation:XValidation:rule="has(self.version) || has(self.image)",message="set version or image"
// +kubebuilder:validation:XValidation:rule="has(self.blobs) || !has(self.replicas) || self.replicas <= 1",message="more than one replica needs blobs: an object store they share"
// +kubebuilder:validation:XValidation:rule="has(self.blobs) || !has(self.registry) || !has(self.registry.bucket)",message="registry.bucket needs blobs"
// +kubebuilder:validation:XValidation:rule="!has(self.identityProviders) || size(self.identityProviders) == 0 || has(self.enterprise)",message="identityProviders need an enterprise"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.enterprise) || has(self.enterprise)",message="the enterprise can't be removed"
// +kubebuilder:validation:XValidation:rule="!has(self.smtp) || !has(self.smtp.skipVerify) || !self.smtp.skipVerify",message="Hagane always verifies the mail server's certificate"
// +kubebuilder:validation:XValidation:rule="has(self.blobs) || !has(self.search) || (has(self.search.nodes) && self.search.nodes <= 1)",message="more than one search node (three unless set) needs blobs: an object store they share"
// +kubebuilder:validation:XValidation:rule="!has(self.signing) || !has(self.signing.tokenSecret) || (has(self.secrets) && has(self.secrets.bao))",message="signing.tokenSecret needs secrets.bao"
type HaganeSpec struct {
	// version is the Hagane release to run, such as 0.42.0. It picks the
	// image ghcr.io/hyperspike/hagane:<version>. Changing it upgrades the
	// install.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z][0-9A-Za-z.+_-]*$`
	// +optional
	Version string `json:"version,omitempty"`

	// image of Hagane, in place of the one version picks. Every Hagane
	// process and command runs from it.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Image string `json:"image,omitempty"`

	// imagePullSecrets for Hagane's and gitdb's images.
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// replicas of the API (hagane serve). Defaults to 1. More than one
	// needs blobs.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// ingress exposes Hagane through an Ingress for ingress.host, which is
	// Hagane's external address (HAGANE_BASE_URL, https://<host>) and the
	// issuer gitdb trusts for users' git tokens.
	// +optional
	Ingress *IngressSpec `json:"ingress,omitempty"`

	// gateway exposes Hagane through an HTTPRoute for gateway.host, in
	// place of ingress.
	// +optional
	Gateway *GatewaySpec `json:"gateway,omitempty"`

	// certIssuer signs the install's internal CA, which is then an
	// intermediate of it. Unset, the internal CA is self-signed. The
	// internal CA signs gitdb's mutual TLS, the gitdb router's API
	// certificate and Hagane's authz listener.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	CertIssuer string `json:"certIssuer,omitempty"`

	// certIssuerType is ClusterIssuer or Issuer, the kind of certIssuer.
	// Defaults to ClusterIssuer.
	// +kubebuilder:validation:Enum=ClusterIssuer;Issuer
	// +optional
	CertIssuerType string `json:"certIssuerType,omitempty"`

	// postgres is the CloudNativePG Cluster <name>-db that holds Hagane's
	// databases (hagane, hagane_signals) and gitdb's.
	// +optional
	Postgres HaganePostgresSpec `json:"postgres,omitempty"`

	// gitdb is the git storage Hagane keeps its repositories in: a NodeSet
	// that a gitdb-operator of this install runs, and gitdb's routers and
	// reconcilers.
	// +required
	Gitdb HaganeGitdbSpec `json:"gitdb"`

	// valkey is a Valkey <name>-valkey for Hagane, standalone with AOF,
	// run through valkey-operator when set: rate-limit buckets every
	// replica shares, the results cache, and sign-ins during a maintenance
	// window. Without it, each replica keeps its own buckets and nobody
	// new can sign in while Hagane is read-only. Removing it deletes the
	// Valkey.
	// +optional
	Valkey *HaganeValkeySpec `json:"valkey,omitempty"`

	// secrets is where Hagane seals secrets (Actions secrets, tokens it
	// keeps, signing keys).
	// +optional
	Secrets HaganeSecretsSpec `json:"secrets,omitempty"`

	// signing is how gitdb signs the commits and tags Hagane's API writes:
	// merges, squashes, web edits, cherry-picks and tags. Pushed commits keep
	// their own signatures. Unset, they are signed in format openpgp; set
	// signing.disabled to write them unsigned. Without secrets.bao the
	// operator generates an Ed25519 key, once, into the Secret
	// <name>-signing-key. A Cell install on gitdb before 0.2.4 signs in
	// format openpgp only with secrets.bao (SigningReady says so), as its
	// nodes can't keep a file key's creation time. With secrets.bao the
	// key is the Transit key gitdb-signing, which the operator or gitdb
	// makes, if the token may. The public key
	// is in the ConfigMap <name>-signing-key-public, key signing-key.gpg
	// (armored, for gpg --import or Argo CD) and signing-key.pub (SSH).
	// +optional
	Signing *HaganeSigning `json:"signing,omitempty"`

	// blobs is the object store for attachments, LFS, releases, packages
	// and Actions artifacts. Unset, they are kept on a volume of
	// storage.size, which only one replica can use.
	// +optional
	Blobs *HaganeBlobsSpec `json:"blobs,omitempty"`

	// storage is the volume for blobs when blobs is unset.
	// +optional
	Storage *HaganeStorageSpec `json:"storage,omitempty"`

	// licence is a Secret with Hagane's licence in its key "licence".
	// Hagane installs it at start and checks it hourly. Unset, Hagane runs
	// its trial.
	// +optional
	Licence *corev1.LocalObjectReference `json:"licence,omitempty"`

	// graph turns on the code graph: its database, codeboard, on the same
	// Cluster with the vector and graph extensions, its roles and logins,
	// and the builders that make a graph of each pushed branch. Unset,
	// Hagane serves no graphs.
	// +optional
	Graph *HaganeGraphSpec `json:"graph,omitempty"`

	// smtp is the mail server notifications are sent through. Unset,
	// Hagane mails nothing. Hagane always verifies the server's
	// certificate, so smtp.skipVerify is refused, and notifyMail and the
	// like are Gitea's and not used.
	// +optional
	SMTP *SMTPSpec `json:"smtp,omitempty"`

	// enterprise is the install's enterprise, made with `hagane enterprise
	// create`: the tenancy above orgs, whose people the identity providers
	// sign in. Needed with identityProviders. Its slug can't change; a
	// changed name isn't applied to one that exists. Unset, the operator
	// makes one with the Hagane's name as its slug (status.enterprise), so
	// Orgs, Repos and Users work on it; set later, it must name that one.
	// +optional
	Enterprise *HaganeEnterpriseSpec `json:"enterprise,omitempty"`

	// scimProvider is the identity provider, a slug among
	// identityProviders, through whose SCIM the operator provisions the
	// people Users declare: they sign in through it. Defaults to the first
	// of identityProviders. The operator holds a SCIM token of its own
	// (holder forge-operator, in <name>-scim-token), so the IdP's own SCIM
	// feed keeps working beside it; the operator never takes over a person
	// it didn't provision.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	ScimProvider string `json:"scimProvider,omitempty"`

	// identityProviders are spec.enterprise's OIDC identity providers,
	// added with `hagane idp add`, their client id, name and
	// auto-provisioning changed with `hagane idp set`, and their client
	// secrets set with `hagane idp secret` whenever the Secret changes. One
	// removed from the list is disabled, not deleted. Hagane keeps a
	// provider's issuer and subject claim, so a change to those is
	// reported, for a person to make as a new provider.
	// +listType=map
	// +listMapKey=slug
	// +kubebuilder:validation:MaxItems=32
	// +optional
	IdentityProviders []HaganeIdentityProviderSpec `json:"identityProviders,omitempty"`

	// trustCA is a Secret whose key ca.crt holds PEM certificates Hagane
	// trusts for its outbound HTTPS beside the public roots: identity
	// providers, webhooks, mirrors and importers signed by a private CA.
	// It's mounted on Hagane's pods and Jobs and added through
	// SSL_CERT_DIR, so the image's public CAs stay trusted. Changing it
	// rolls Hagane.
	// +optional
	TrustCA *corev1.LocalObjectReference `json:"trustCA,omitempty"`

	// spiffe has the Hagane trust a SPIFFE trust domain, and the operator
	// authenticate to it with JWT-SVIDs in place of its token Secret
	// (docs/design/hagane-spiffe.md). Removing it stops trusting the
	// domain, which revokes every SVID Hagane accepted from it.
	// +optional
	Spiffe *HaganeSpiffeSpec `json:"spiffe,omitempty"`

	// webhookHosts are hosts Hagane's webhooks may deliver to even when
	// they resolve to private addresses, such as an in-cluster Argo CD:
	// <service>.<namespace>.svc, with an optional :port. They are matched
	// exactly, ignoring case, against the webhook URL's host, so a name
	// that resolves to the same address isn't admitted. Other private
	// addresses stay refused. It sets HAGANE_WEBHOOK_ALLOWED_HOSTS on
	// hagane serve, which delivers webhooks; changing it rolls Hagane.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`
	WebhookHosts []string `json:"webhookHosts,omitempty"`

	// env adds environment variables to Hagane's pods, such as
	// HAGANE_TRUSTED_PROXIES or HAGANE_SMTP_URL. A variable the operator
	// sets keeps the operator's value.
	// +kubebuilder:validation:MaxItems=128
	// +listType=map
	// +listMapKey=name
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// resources of each Hagane pod.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// nodeSelector for Hagane's pods.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations for Hagane's pods.
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// affinity of Hagane's pods.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// podAnnotations are added to Hagane's pods.
	// +optional
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`

	// search runs Hagane's distributed issue index: the API runs as a
	// StatefulSet of search nodes, each holding some of the index's shards
	// on a volume of its own, in place of the Deployment, and replicas is
	// not used. Unset, Postgres answers issue searches.
	// +optional
	Search *HaganeSearchSpec `json:"search,omitempty"`

	// registry serves an OCI registry, container images and Helm charts,
	// at the repos' addresses, through Hagane's registry door in front of
	// a private CNCF distribution that keeps the bytes. On one pod, serve
	// is the door and distribution runs in the pod. Unset, there is none.
	// +optional
	Registry *HaganeRegistrySpec `json:"registry,omitempty"`

	// upgrade says how a change of version or image is carried out. Each
	// upgrade first runs the new image's `hagane upgrade check`, which says
	// whether it can go online, needs a maintenance window, or is blocked;
	// a blocked one keeps the running release.
	// +optional
	Upgrade HaganeUpgradeSpec `json:"upgrade,omitempty"`
}

// HaganeSigning is how gitdb signs what Hagane's API writes.
type HaganeSigning struct {
	// disabled writes merges, squashes and web edits unsigned. The key is
	// kept, so turning signing back on signs with it again.
	// +optional
	Disabled bool `json:"disabled,omitempty"`

	// format of the signatures: openpgp, which gpg, git's default and Argo
	// CD verify, or ssh (git's gpg.format=ssh). The key is the same in
	// both, so a change signs only new commits in the new format, and old
	// ones keep verifying. Defaults to openpgp.
	// +kubebuilder:validation:Enum=openpgp;ssh
	// +kubebuilder:default:=openpgp
	// +optional
	Format string `json:"format,omitempty"`

	// tokenSecret is the key of a Secret holding gitdb's OpenBao token, with
	// secrets.bao. It must be allowed to update on
	// <transitMount>/sign/gitdb-signing* and to read on
	// <transitMount>/keys/gitdb-signing*, and, until the key is made, to
	// create on <transitMount>/keys/gitdb-signing. gitdb reads it at start,
	// so a change rolls gitdb. Defaults to secrets.bao.tokenSecret.
	// +optional
	TokenSecret *corev1.SecretKeySelector `json:"tokenSecret,omitempty"`
}

// HaganeValkeySpec is Hagane's Valkey. It has no settings yet.
type HaganeValkeySpec struct{}

// HaganeSearchSpec is the issue index's nodes. Only a process that is a
// node uses the index, so they are the API.
type HaganeSearchSpec struct {
	// nodes is how many search nodes, and so API replicas, run. Each
	// shard has two replicas on different nodes, so three or more keep
	// every shard answering through a node's restart. Defaults to 3.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +optional
	Nodes *int32 `json:"nodes,omitempty"`

	// storage is each node's volume for its shards. They can be rebuilt
	// from Postgres, so they aren't backed up. Defaults to 10Gi.
	// +optional
	Storage HaganeStorageSpec `json:"storage,omitempty"`

	// resources of each node, in place of spec.resources.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// HaganeGraphSpec is the code graph.
type HaganeGraphSpec struct {
	// builders is how many graphs each API pod builds at once from pushed
	// branches. Defaults to Hagane's, 1.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=16
	// +optional
	Builders *int32 `json:"builders,omitempty"`

	// analysis runs Codeboard's analysers in each build (Go vet, the
	// security, source and graph rules) and stores their findings.
	// Defaults to true.
	// +optional
	Analysis *bool `json:"analysis,omitempty"`

	// dependencies fetches the public packages repos use (Go, Cargo, npm,
	// PyPI, Maven, NuGet) into the dependency graphs, with their
	// advisories, which needs egress to their registries. Defaults to
	// true.
	// +optional
	Dependencies *bool `json:"dependencies,omitempty"`
}

// HaganeIdentityProviderSpec is one OIDC identity provider of an
// enterprise.
// +kubebuilder:validation:XValidation:rule="has(self.issuer) != has(self.entraTenant)",message="set exactly one of issuer and entraTenant"
// +kubebuilder:validation:XValidation:rule="!has(self.entraTenant) || !has(self.subjectClaim)",message="entraTenant sets the subject claim (oid)"
type HaganeIdentityProviderSpec struct {
	// slug names the provider in its sign-in URL, /login/<slug>.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Slug string `json:"slug"`

	// name is what the sign-in button says. Defaults to the slug.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Name string `json:"name,omitempty"`

	// issuer is the provider's issuer URL. Not for Entra ID: use
	// entraTenant.
	// +kubebuilder:validation:Pattern=`^https://`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Issuer string `json:"issuer,omitempty"`

	// entraTenant is an Entra ID tenant's id, which pins the provider to
	// that tenant and signs people in by their oid.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	// +optional
	EntraTenant string `json:"entraTenant,omitempty"`

	// subjectClaim is the ID token's claim that is the person's subject.
	// Defaults to sub.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	SubjectClaim string `json:"subjectClaim,omitempty"`

	// clientID is Hagane's client id at the provider.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +required
	ClientID string `json:"clientID"`

	// clientSecret is a Secret's key holding the client secret.
	// +optional
	ClientSecret *corev1.SecretKeySelector `json:"clientSecret,omitempty"`

	// autoProvision creates a user on an unknown subject's first sign-in.
	// +optional
	AutoProvision bool `json:"autoProvision,omitempty"`
}

// HaganeIdentityProviderStatus is what the operator last applied of one
// provider.
type HaganeIdentityProviderStatus struct {
	// slug of the provider.
	// +required
	Slug string `json:"slug"`

	// added is the hash of what it was added with that Hagane keeps: its
	// issuer, Entra tenant and subject claim.
	// +optional
	Added string `json:"added,omitempty"`

	// settings is the hash of the client id, name and auto-provisioning
	// last set.
	// +optional
	Settings string `json:"settings,omitempty"`

	// disabled is true once it left the spec and was disabled.
	// +optional
	Disabled bool `json:"disabled,omitempty"`

	// secret is the hash of the client secret last set.
	// +optional
	Secret string `json:"secret,omitempty"`
}

// HaganeEnterpriseSpec is the install's enterprise.
// +kubebuilder:validation:XValidation:rule="self.slug == oldSelf.slug",message="the enterprise's slug can't change"
type HaganeEnterpriseSpec struct {
	// slug names the enterprise.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`
	// +required
	Slug string `json:"slug"`

	// name is shown to people. Defaults to the slug.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Name string `json:"name,omitempty"`
}

// HaganeRegistrySpec is the OCI registry.
type HaganeRegistrySpec struct {
	// host is the registry's own host, if it has one: clients then find
	// /v2/ only there. Unset, the registry is at Hagane's host. It is
	// added to the Ingress or HTTPRoute, whose certificate must cover it.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Host string `json:"host,omitempty"`

	// replicas of the door (hagane registry) and, with a bucket, of
	// distribution; on a volume, distribution runs one. Defaults to 1.
	// Above 1, a new install is a cell: one pod has serve as its door.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// bucket keeps the bytes in spec.blobs' bucket, under prefix
	// (default registry), rather than on a volume. Needs spec.blobs.
	// +optional
	Bucket *HaganeRegistryBucketSpec `json:"bucket,omitempty"`

	// storage is distribution's volume, when the bytes aren't in a
	// bucket. Defaults to 10Gi.
	// +optional
	Storage *HaganeStorageSpec `json:"storage,omitempty"`

	// image is distribution's image, 3.1.5 or later. Defaults to the
	// release this operator is tested with.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Image string `json:"image,omitempty"`

	// resources of distribution's pods.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// HaganeRegistryBucketSpec is where in spec.blobs' bucket the registry
// keeps its bytes.
type HaganeRegistryBucketSpec struct {
	// region is the bucket's region, which distribution needs. Defaults
	// to us-east-1, which a custom endpoint such as MinIO accepts.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Region string `json:"region,omitempty"`

	// prefix is the registry's directory in the bucket, after the prefix
	// of spec.blobs.url. Defaults to registry.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// redirect sends pulls to the bucket itself. Clients, kubelets too,
	// must reach it. Defaults to true without spec.blobs.endpoint, false
	// with one, as one is often reached only inside the cluster.
	// +optional
	Redirect *bool `json:"redirect,omitempty"`
}

// HaganeUpgradeSpec is how upgrades run.
type HaganeUpgradeSpec struct {
	// maintenance is whether an upgrade whose check needs a maintenance
	// window (writes refused while it migrates) may run one by itself:
	// Allow, or Deny to wait until the annotation
	// hyperspike.io/allow-maintenance names the target image.
	// +kubebuilder:validation:Enum=Allow;Deny
	// +kubebuilder:default:=Allow
	// +optional
	Maintenance string `json:"maintenance,omitempty"`

	// drainSeconds is how long running work (Actions jobs) may finish when
	// a maintenance window starts, before the install is read-only. 0 is
	// read-only at once. Defaults to 600.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=86400
	// +optional
	DrainSeconds *int32 `json:"drainSeconds,omitempty"`

	// allowNoBackup lets an upgrade go ahead without a restorable backup cut
	// from the last hour, which the check otherwise blocks on.
	// +optional
	AllowNoBackup bool `json:"allowNoBackup,omitempty"`
}

// HaganeUpgradeStatus is the upgrade under way, or the last one blocked.
type HaganeUpgradeStatus struct {
	// from is the image running when it started.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	From string `json:"from,omitempty"`

	// to is the image being upgraded to.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	To string `json:"to,omitempty"`

	// gitdbFrom is the gitdb release running when it started.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	GitdbFrom string `json:"gitdbFrom,omitempty"`

	// gitdbTo is the gitdb release being upgraded to.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	GitdbTo string `json:"gitdbTo,omitempty"`

	// plan is the check's answer: online, maintenance or blocked.
	// +kubebuilder:validation:Enum=online;maintenance;blocked
	// +optional
	Plan string `json:"plan,omitempty"`

	// step is where the upgrade is: Checking, Blocked, MaintenanceNeeded,
	// Gitdb, Draining, Migrating, Rolling or Ending. A step that failed
	// stays, with the Upgrading condition's reason Failed.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Step string `json:"step,omitempty"`

	// attempt counts the checks run for this target; each has its own Job.
	// +optional
	Attempt int32 `json:"attempt,omitempty"`

	// checkedGeneration is the generation the last check ran for: a change
	// to the spec checks again.
	// +optional
	CheckedGeneration int64 `json:"checkedGeneration,omitempty"`

	// checkedAt is when the last check finished.
	// +optional
	CheckedAt *metav1.Time `json:"checkedAt,omitempty"`

	// startedAt is when the upgrade to this target started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// maintenanceOn says the upgrade turned a maintenance window on, which
	// it turns off at the end (or when the upgrade is abandoned).
	// +optional
	MaintenanceOn bool `json:"maintenanceOn,omitempty"`

	// results are the check's, the ones that warned or blocked first.
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Results []HaganeCheckResult `json:"results,omitempty"`
}

// HaganeCheckResult is one result of `hagane upgrade check`.
type HaganeCheckResult struct {
	// check is its name, such as "schema: hagane" or "backups".
	// +kubebuilder:validation:MaxLength=128
	// +required
	Check string `json:"check"`

	// status is pass, warn or block.
	// +kubebuilder:validation:Enum=pass;warn;block
	// +required
	Status string `json:"status"`

	// detail says why, cut to 512 characters.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Detail string `json:"detail,omitempty"`
}

// HaganePostgresSpec is the CloudNativePG Cluster of a Hagane.
type HaganePostgresSpec struct {
	// instances is the number of Postgres instances: a primary and
	// instances-1 replicas. Defaults to 1.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=9
	// +optional
	Instances int32 `json:"instances,omitempty"`

	// resources for each Postgres instance.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// size of each instance's volume. Defaults to 10Gi. CloudNativePG grows
	// the volumes when it grows and the StorageClass allows it.
	// +optional
	Size *resource.Quantity `json:"size,omitempty"`

	// storageClassName of the instances' volumes.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// image is the Postgres image the instances run. Defaults to Hagane's
	// own, ghcr.io/hyperspike/hagane-postgres:18: CloudNativePG's standard
	// image with pgGraph and the statement extensions Hagane uses.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Image string `json:"image,omitempty"`
}

// HaganeGitdbSpec is the gitdb of a Hagane.
type HaganeGitdbSpec struct {
	// version is the gitdb release, the tag of each gitdb image.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z][0-9A-Za-z.+_-]*$`
	// +required
	Version string `json:"version"`

	// registry the gitdb images are pulled from, as
	// <registry>/gitdb-<component>:<version>. Defaults to
	// ghcr.io/hyperspike.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Registry string `json:"registry,omitempty"`

	// replicas is the number of gitdb nodes, each with its own volume.
	// 1 runs gitdb on one node, without replicas. Unset, a new install is
	// one pod (status.topology Pod) with its one node in Hagane's pod, and
	// an install that is a cell has 3.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// routers is the number of gitdb routers. Defaults to 2.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=32
	// +optional
	Routers int32 `json:"routers,omitempty"`

	// storage of each node.
	// +optional
	Storage HaganeStorageSpec `json:"storage,omitempty"`

	// resources of each node.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// HaganeStorageSpec is a volume's size and class.
type HaganeStorageSpec struct {
	// size of the volume. Defaults to 10Gi.
	// +optional
	Size *resource.Quantity `json:"size,omitempty"`

	// storageClassName of the volume.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`
}

// HaganeSecretsSpec is where Hagane seals its secrets.
type HaganeSecretsSpec struct {
	// bao is an OpenBao (or Vault) whose Transit engine seals Hagane's
	// secrets and keeps its signing keys. Unset, the operator makes a key
	// file, <name>-secrets-key, which is for development only: the
	// SecretsReady condition is False with reason DevelopmentKey.
	// +optional
	Bao *HaganeBaoSpec `json:"bao,omitempty"`
}

// HaganeBaoSpec is the OpenBao Hagane seals with.
type HaganeBaoSpec struct {
	// address of OpenBao, such as https://bao.vault.svc:8200. Its
	// certificate must chain to the system roots, or to caSecret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://`
	// +required
	Address string `json:"address"`

	// tokenSecret is the key of a Secret holding Hagane's OpenBao token.
	// Hagane reads it at each use, so a renewed token needs no restart.
	// +required
	TokenSecret corev1.SecretKeySelector `json:"tokenSecret"`

	// transitMount is the Transit engine's mount. Defaults to transit.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	TransitMount string `json:"transitMount,omitempty"`

	// transitKey is the Transit key that seals secrets. Defaults to
	// hagane-secrets.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	TransitKey string `json:"transitKey,omitempty"`

	// caSecret is the key of a Secret holding the PEM certificates OpenBao's
	// chains to, when a private CA signs it. Hagane trusts only those for
	// OpenBao (HAGANE_BAO_CA_FILE): its secrets, its signing keys and the
	// upgrade check's probe. Changing it rolls Hagane.
	// +optional
	CASecret *corev1.SecretKeySelector `json:"caSecret,omitempty"`
}

// HaganeBlobsSpec is an existing bucket Hagane keeps its blobs in.
type HaganeBlobsSpec struct {
	// url of the bucket and prefix, s3://bucket/prefix.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^s3://[^/]+`
	// +required
	URL string `json:"url"`

	// endpoint of an S3-compatible store, when not AWS.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// pathStyle addresses the bucket in the path, as MinIO and Ceph need.
	// +optional
	PathStyle bool `json:"pathStyle,omitempty"`

	// credentialsSecret holds AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY
	// (and AWS_REGION if needed), given to Hagane as they are. Unset,
	// Hagane uses the AWS credential chain, such as IRSA.
	// +optional
	CredentialsSecret *corev1.LocalObjectReference `json:"credentialsSecret,omitempty"`
}

// HaganeStatus is the observed state of a Hagane.
type HaganeStatus struct {
	// observedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions of the install. "Ready" is True once every part is up and Hagane's API
	// is available. "DatabaseReady", "CacheReady", "GitdbReady",
	// "Migrated" and "InstanceReady" follow each part,
	// "SecretsReady" is False with reason DevelopmentKey without
	// secrets.bao, and "SigningReady" says whether gitdb signs what the
	// API writes.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// version is the Hagane release running.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Version string `json:"version,omitempty"`

	// image is the Hagane image running.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Image string `json:"image,omitempty"`

	// url is Hagane's external address.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	URL string `json:"url,omitempty"`

	// gitdbVersion is the gitdb release its nodes run.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	GitdbVersion string `json:"gitdbVersion,omitempty"`

	// topology is the install's shape. Pod is one pod running Hagane and
	// gitdb's node, router and reconciler, with no gitdb-operator; a new
	// install is one while replicas, gitdb.replicas and gitdb.routers are
	// at most 1 and search and the registry are off. Cell is everything
	// else, and an install from before topology. It is decided once.
	// +kubebuilder:validation:Enum=Pod;Cell
	// +optional
	Topology string `json:"topology,omitempty"`

	// upgrade is the upgrade under way, or the last one blocked; empty
	// when the running release is the one asked for.
	// +optional
	Upgrade *HaganeUpgradeStatus `json:"upgrade,omitempty"`

	// enterprise is the slug of the enterprise the operator made, or found.
	// +optional
	Enterprise string `json:"enterprise,omitempty"`

	// identityProviders are the providers the operator has applied.
	// +listType=map
	// +listMapKey=slug
	// +optional
	IdentityProviders []HaganeIdentityProviderStatus `json:"identityProviders,omitempty"`

	// spiffe is what the operator set up for spec.spiffe.
	// +optional
	Spiffe *HaganeSpiffeStatus `json:"spiffe,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// Hagane is a Hagane forge: Hagane, its gitdb, their Postgres and, when
// asked for, Valkey.
//
// Its name is at most 41 characters: its gitdb NodeSet is
// <name>-gitdb-node, which gitdb caps at 52 so its node ids, the NodeSet's
// name and a serial, fit in pod hostnames. The rule holds for new
// Haganes only, so one made before it can still be updated.
// +kubebuilder:validation:XValidation:rule="oldSelf.hasValue() || size(self.metadata.name) <= 41",message="a Hagane's name is at most 41 characters: its gitdb NodeSet, <name>-gitdb-node, is at most 52",optionalOldSelf=true
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".status.version"
// +kubebuilder:printcolumn:name="URL",type="string",JSONPath=".status.url"
// +kubebuilder:printcolumn:name="Reason",type="string",priority=1,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type Hagane struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the desired state of the install.
	// +required
	Spec HaganeSpec `json:"spec"`
	// status is the observed state of the install.
	// +optional
	Status HaganeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// HaganeList is a list of Hagane installs.
type HaganeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of Hagane installs.
	// +required
	Items []Hagane `json:"items"`
}
