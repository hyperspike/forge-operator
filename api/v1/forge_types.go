/*
Copyright 2024.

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
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// ForgeSpec is the desired state of a Gitea or Forgejo instance.
// +kubebuilder:validation:XValidation:rule="!has(self.gateway) || !has(self.ingress) || (!has(self.ingress.host) && !has(self.ingress.className) && !has(self.ingress.annotations) && !has(self.ingress.certificate))",message="ingress and gateway are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="!has(self.gateway) || !has(self.gateway.certificate) || has(self.gateway.certificate.issuer) || has(self.certIssuer)",message="gateway.certificate needs an issuer, or spec.certIssuer to default to"
// +kubebuilder:validation:XValidation:rule="!has(self.ingress) || !has(self.ingress.certificate) || has(self.ingress.certificate.issuer) || has(self.certIssuer)",message="ingress.certificate needs an issuer, or spec.certIssuer to default to"
// +kubebuilder:validation:XValidation:rule="!has(self.trustCertIssuer) || !self.trustCertIssuer || (has(self.tls) && self.tls)",message="trustCertIssuer needs tls"
// +kubebuilder:validation:XValidation:rule="!has(self.backup) || (has(self.objectStorage) && has(self.objectStorage.type) && self.objectStorage.type in ['s3', 'gcs', 'azure', 'rook', 'b2'])",message="backup needs objectStorage of type s3, gcs, azure, rook or b2"
// +kubebuilder:validation:XValidation:rule="!has(self.backup) || !has(self.backup.offsite) || !has(self.objectStorage) || !has(self.objectStorage.type) || self.objectStorage.type != self.backup.offsite.type",message="backup.offsite is for another provider than objectStorage's; backups already go to objectStorage's"
// +kubebuilder:validation:XValidation:rule="!has(self.restore) || (has(self.objectStorage) && has(self.objectStorage.type) && self.objectStorage.type in ['s3', 'gcs', 'azure', 'rook', 'b2'])",message="restore needs objectStorage of type s3, gcs, azure, rook or b2"
// +kubebuilder:validation:XValidation:rule="!has(self.restore) || !has(self.restore.source) || (has(self.objectStorage) && (self.restore.source.type == self.objectStorage.type || self.restore.source.type == 'b2'))",message="restore.source must be in the instance's objectStorage type, or b2"
// +kubebuilder:validation:XValidation:rule="!has(self.restore) || (has(oldSelf.restore) && self.restore == oldSelf.restore)",message="restore can only be set when the Gitea is created, and can't change"
// +kubebuilder:validation:XValidation:rule="!has(self.smtp) || ((!has(self.config) || self.config.all(c, c.section.lowerAscii() != 'mailer' && (c.section.lowerAscii() != 'service' || c.settings.all(k, k.upperAscii() != 'ENABLE_NOTIFY_MAIL')))) && (!has(self.configFrom) || self.configFrom.all(e, e.section.lowerAscii() != 'mailer' && (e.section.lowerAscii() != 'service' || e.key.upperAscii() != 'ENABLE_NOTIFY_MAIL'))))",message="with smtp set, the operator owns [mailer] and [service] ENABLE_NOTIFY_MAIL"
// +kubebuilder:validation:XValidation:rule="!has(self.prometheus) || !self.prometheus || ((!has(self.config) || self.config.all(c, c.section.lowerAscii() != 'metrics' || c.settings.all(k, !(k.upperAscii() in ['ENABLED', 'TOKEN'])))) && (!has(self.configFrom) || self.configFrom.all(e, e.section.lowerAscii() != 'metrics' || !(e.key.upperAscii() in ['ENABLED', 'TOKEN']))))",message="with prometheus set, the operator owns [metrics] ENABLED and TOKEN"
// +kubebuilder:validation:XValidation:rule="!has(self.signing) || ((!has(self.config) || self.config.all(c, c.section.lowerAscii() != 'repository.signing' || c.settings.all(k, !(k.upperAscii() in ['SIGNING_KEY', 'SIGNING_NAME', 'SIGNING_EMAIL', 'SIGNING_FORMAT', 'FORMAT'])))) && (!has(self.configFrom) || self.configFrom.all(e, e.section.lowerAscii() != 'repository.signing' || !(e.key.upperAscii() in ['SIGNING_KEY', 'SIGNING_NAME', 'SIGNING_EMAIL', 'SIGNING_FORMAT', 'FORMAT']))))",message="with signing set, the operator owns [repository.signing] SIGNING_KEY, SIGNING_NAME, SIGNING_EMAIL, SIGNING_FORMAT and FORMAT"
// +kubebuilder:validation:XValidation:rule="!has(self.objectStorage) || !has(self.objectStorage.type) || self.objectStorage.type != 'azure' || !has(self.image) || !self.image.lowerAscii().matches('^([^@]*forgejo[^@]*/|([^@]*/)?[^@:/]*forgejo)')",message="Forgejo can't use objectStorage of type azure"
// +kubebuilder:validation:XValidation:rule="!has(self.objectStorage) || !has(self.objectStorage.credentials) || self.objectStorage.credentials != 'webIdentity' || !has(self.image) || !self.image.lowerAscii().matches('^([^@]*forgejo[^@]*/|([^@]*/)?[^@:/]*forgejo)')",message="Forgejo can't use objectStorage credentials webIdentity"
type ForgeSpec struct {
	// ingress for external access. Leave it unset when using gateway.
	// +optional
	Ingress IngressSpec `json:"ingress,omitempty"`

	// gateway exposes Gitea through the Gateway API instead of an Ingress:
	// the operator creates an HTTPRoute, and optionally a TCPRoute for SSH,
	// attached to existing Gateways. No Ingress is created while it is set.
	// Mutually exclusive with ingress.
	// +optional
	Gateway *GatewaySpec `json:"gateway,omitempty"`

	// objectStorage puts Gitea's attachments, LFS objects and packages in a bucket.
	// +optional
	ObjectStorage *ObjectSpec `json:"objectStorage,omitempty"`

	// smtp configures outgoing mail, used for notifications, password resets
	// and registration confirmation. Changing it restarts Gitea.
	// +optional
	SMTP *SMTPSpec `json:"smtp,omitempty"`

	// signing has the forge sign the commits it makes itself (initial
	// commits, web edits, merges, wiki pages) with an instance key. Set it,
	// even empty, to turn signing on; unset, the forge doesn't sign. With no
	// secretRef the operator generates the key and keeps it in the
	// <name>-signing Secret. Which commits are signed is the forge's own
	// [repository.signing] setting, e.g. INITIAL_COMMIT or MERGES, which
	// config can set.
	// +optional
	Signing *SigningSpec `json:"signing,omitempty"`

	// audit records security-relevant events (sign-ins, tokens, keys,
	// membership, permissions, settings) in the forge's audit log. On Gitea
	// 28 and later this is Gitea's own log, stored in its database and shown
	// under Site Administration; the AuditReady condition reports whether
	// it is on. Forgejo has no audit log of its own: anvil derives one from
	// the database's logical replication change feed and writes it to its
	// stdout, which needs the operator's managed Postgres (Zalando or
	// CloudNativePG). On both forges Postgres also logs schema and role
	// changes through pgaudit; PGAuditReady reports it. Changing it
	// restarts the forge.
	// +optional
	Audit *AuditSpec `json:"audit,omitempty"`

	// config sets app.ini values the operator doesn't model, one entry per
	// section, e.g. {section: service, settings: {DISABLE_REGISTRATION:
	// "true"}}. The root section, before any [section], is DEFAULT. Keys
	// are upper-cased and passed to the forge unchanged, so Gitea and
	// Forgejo each take their own; a value here replaces the operator's
	// default for that key. Keys the operator owns can't be set: [database],
	// [storage] and [storage.*], STORAGE_TYPE, MINIO_* and AZURE_BLOB_* in
	// any section, [server]'s URLs, listen addresses, ports, SSH and TLS
	// settings, the secrets in [security], [oauth2] and [server],
	// [repository] ROOT, the cache, session and queue backends (including
	// [queue.*]), the indexer
	// settings spec.indexer sets, [mailer] and [service] ENABLE_NOTIFY_MAIL
	// with spec.smtp, [metrics] ENABLED and TOKEN with spec.prometheus, and
	// [repository.signing] SIGNING_KEY, SIGNING_NAME, SIGNING_EMAIL,
	// SIGNING_FORMAT and FORMAT with spec.signing.
	// Section and key names are letters and digits joined by single
	// underscores (sections also by . and -), and can't hold _0X.._
	// escapes. Changing it rolls the Gitea pod; while a setting can't be
	// applied the pod keeps the ones it runs with.
	// +listType=map
	// +listMapKey=section
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Config []ConfigSection `json:"config,omitempty"`

	// configFrom sets app.ini values from Secrets, for values that are
	// credentials. The same keys as config are reserved, and a key can't be
	// set in both. The Secrets are watched: changing one rolls the Gitea
	// pod. Until every referenced Secret and key that isn't optional exists,
	// the pod keeps the settings it runs with and ConfigReady is False.
	// +listType=map
	// +listMapKey=section
	// +listMapKey=key
	// +kubebuilder:validation:MaxItems=64
	// +optional
	ConfigFrom []ConfigFromSource `json:"configFrom,omitempty"`

	// indexer picks the issue and code search backends. Unset, issues are
	// searched in the database and code search is off.
	// +optional
	Indexer *IndexerSpec `json:"indexer,omitempty"`

	// externalSSH creates a LoadBalancer Service named <name>-ssh exposing git-over-SSH on
	// port 22. SSH is always available in-cluster on the main Service.
	// +optional
	ExternalSSH bool `json:"externalSSH,omitempty"`

	// sshHostname is advertised in SSH clone URLs, when different from the ingress
	// or gateway host (e.g. a DNS name pointing at the SSH LoadBalancer).
	// +optional
	SSHHostname string `json:"sshHostname,omitempty"`

	// sshService configures the SSH LoadBalancer Service created by externalSSH.
	// +optional
	SSHService *SSHServiceSpec `json:"sshService,omitempty"`

	// nodeSelector constrains the Gitea pod to nodes with these labels, e.g.
	// to pin an instance to nodes with public IPs.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations for the Gitea pod.
	// +listType=atomic
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// affinity for the Gitea pod.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// topologySpreadConstraints for the Gitea pod. Its labelSelector can
	// match app.kubernetes.io/instance=<name>, which every Gitea pod has.
	// +listType=atomic
	// +optional
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`

	// priorityClassName is the PriorityClass of the Gitea pod.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// hostAliases are added to the Gitea pod's /etc/hosts, e.g. for mirror
	// or webhook hosts that DNS doesn't resolve.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	// +optional
	HostAliases []corev1.HostAlias `json:"hostAliases,omitempty"`

	// dnsPolicy of the Gitea pod. Defaults to ClusterFirst.
	// +kubebuilder:validation:Enum=ClusterFirstWithHostNet;ClusterFirst;Default;None
	// +optional
	DNSPolicy corev1.DNSPolicy `json:"dnsPolicy,omitempty"`

	// dnsConfig of the Gitea pod: nameservers, searches and options added
	// to those dnsPolicy gives it, or all of them with dnsPolicy None.
	// +optional
	DNSConfig *corev1.PodDNSConfig `json:"dnsConfig,omitempty"`

	// proxy sends the forge's and anvil's outbound HTTP through an egress
	// proxy: mirrors, migrations, webhooks, avatars, OAuth2 discovery and
	// object storage. It sets HTTP_PROXY, HTTPS_PROXY and NO_PROXY, in both
	// cases, on the forge and anvil containers, and [proxy] PROXY_ENABLED in
	// app.ini, which makes the forge follow them. In-cluster hosts, the
	// Kubernetes API and localhost are always left out of the proxy.
	// Changing it rolls the pod.
	// +optional
	Proxy *ProxySpec `json:"proxy,omitempty"`

	// webhookHosts are hosts the forge's webhooks may deliver to besides
	// public ones, such as an in-cluster Argo CD. The operator adds them,
	// with the runner webhook's host, to the forge's webhook allow list in
	// the form its release reads: [webhook] ALLOWED_HOST_LIST, after
	// "external", for Forgejo and Gitea before 28, and [security]
	// ALLOWED_HOST_LIST with EGRESS_MODE lax for Gitea 28 and later. Gitea
	// 28 admits a private address only by an IP entry, so a host of the
	// form <service>.<namespace>.svc, with or without the cluster domain,
	// is also admitted by that Service's ClusterIPs. The operator watches
	// the Service, and a recreated Service's new address rolls the pod. The
	// Service's namespace must be one the operator watches. "external" is
	// refused, in any case: the operator already admits public hosts, and
	// Gitea 28 drops the entry. Changing it rolls the pod.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule="self.all(h, h.lowerAscii() != 'external')",message="webhookHosts must not name external: public hosts are already allowed"
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9:]([A-Za-z0-9.:-]*[A-Za-z0-9])?$`
	WebhookHosts []string `json:"webhookHosts,omitempty"`

	// extraVolumes are added to the Gitea pod, for extraVolumeMounts,
	// extraInitContainers and extraContainers. A name the operator uses for
	// its own volumes is refused, and Ready is False with PodSpecInvalid.
	// Secrets and ConfigMaps they mount aren't watched: the kubelet updates
	// mounted ones in place, except through subPath, and the pod isn't
	// rolled.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ExtraVolumes []corev1.Volume `json:"extraVolumes,omitempty"`

	// extraVolumeMounts are added to the forge container, e.g. to mount
	// templates or assets under /data/gitea/custom. Each names a volume of
	// the pod, usually one of extraVolumes. A mountPath the operator
	// already mounts something at is refused, and Ready is False with
	// PodSpecInvalid.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ExtraVolumeMounts []corev1.VolumeMount `json:"extraVolumeMounts,omitempty"`

	// extraInitContainers run after the operator's init containers, before
	// the forge starts. One with restartPolicy Always is a sidecar. With
	// rootless, one without a securityContext gets the restricted one the
	// operator's containers have; one with its own must still meet the
	// restricted Pod Security Standard. Their resources are their own:
	// anvilResources doesn't apply. A name the operator uses is refused.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	// +optional
	ExtraInitContainers []corev1.Container `json:"extraInitContainers,omitempty"`

	// extraContainers run beside the forge and anvil, such as a log
	// shipper. securityContext and resources work as in
	// extraInitContainers. A name the operator uses is refused.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	// +optional
	ExtraContainers []corev1.Container `json:"extraContainers,omitempty"`

	// resources for the forge container, and for the migrate init container
	// that runs the forge's binary. Unset, the containers have no requests
	// or limits.
	// +kubebuilder:validation:XValidation:rule="!has(self.claims)",message="resource claims are not supported"
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// anvilResources for the anvil sidecar and the init containers that run
	// anvil's image. Unset, they have no requests or limits.
	// +kubebuilder:validation:XValidation:rule="!has(self.claims)",message="resource claims are not supported"
	// +optional
	AnvilResources *corev1.ResourceRequirements `json:"anvilResources,omitempty"`

	// podAnnotations are added to the Gitea pod. The operator's own
	// annotations, such as hyperspike.io/config-hash, take precedence.
	// Changing them rolls the pod.
	// +optional
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`

	// podLabels are added to the Gitea pod. The operator's
	// app.kubernetes.io labels, which select the pod, take precedence.
	// Changing them rolls the pod.
	// +optional
	PodLabels map[string]string `json:"podLabels,omitempty"`

	// imagePullSecrets name Secrets in the Gitea's namespace with
	// credentials for pulling the forge and anvil images, e.g. from a
	// private or mirrored registry.
	// +listType=atomic
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// serviceAccountAnnotations are added to Gitea's ServiceAccount, e.g. to
	// bind a workload identity on GKE or AKS. Keys under hyperspike.io/ are
	// ignored, as is eks.amazonaws.com/role-arn while objectStorage uses irsa
	// or podIdentity; the operator sets those.
	// +optional
	ServiceAccountAnnotations map[string]string `json:"serviceAccountAnnotations,omitempty"`

	// rootless runs Gitea from the rootless image variant (spec.image with a
	// "-rootless" tag suffix) with every container as UID 1000, no added
	// capabilities and a read-only root filesystem, so the pod meets the
	// "restricted" Pod Security Standard. Turning it on or off rolls the
	// Gitea pod; the data volume is already owned by UID 1000 either way.
	// +kubebuilder:default:=false
	// +optional
	Rootless bool `json:"rootless,omitempty"`

	// prometheus creates ServiceMonitors for Gitea, its anvil sidecar, and
	// its database and cache, labelling what they scrape forge=<name>.
	// Gitea's /metrics and anvil's then require a bearer token, generated
	// into the Secret <name>-metrics-token, which the ServiceMonitor sends.
	// +kubebuilder:default:=false
	// +optional
	Prometheus bool `json:"prometheus,omitempty"`

	// prometheusLabels are added to the ServiceMonitors.
	// +optional
	PrometheusLabels map[string]string `json:"prometheusLabels,omitempty"`

	// image is the Gitea or Forgejo image to run. Unset, the forge runs the
	// Gitea release the operator version is tested with (gitea/gitea:28.5.0
	// for this one), pulled from the manager's --image-registry when that is
	// set, and upgrading the operator upgrades it. Set it to pin a release.
	// Changing it, or the default changing, is guarded (see upgrade): the
	// pod keeps the image it last ran while the change is a downgrade, an
	// upgrade path the forge doesn't support, or waiting for its pre-upgrade
	// backup; the ImageApplied condition says which. Pin a versioned tag: a
	// tag without a version (latest) can't be checked.
	// +optional
	Image string `json:"image,omitempty"`

	// valkey runs a Valkey cache for Gitea.
	// +kubebuilder:default:=false
	// +optional
	Valkey bool `json:"valkey,omitempty"`

	// tls serves Gitea over HTTPS with a certificate from cert-manager.
	// +kubebuilder:default:=false
	// +optional
	TLS bool `json:"tls,omitempty"`

	// certIssuer is the cert-manager issuer for the TLS certificate.
	// +optional
	CertIssuer string `json:"certIssuer,omitempty"`

	// trustCertIssuer adds the CA that issued the forge's TLS certificate to
	// the CAs the forge trusts for its own outbound HTTPS, such as webhooks
	// and mirrors to in-cluster services whose certificates come from the
	// same issuer. Public CAs stay trusted. It mounts only the ca.crt of the
	// forge's TLS Secret and adds it to SSL_CERT_DIR; the forge reads it when
	// it starts, so a rotated CA is trusted after the pod restarts. Needs
	// tls. Changing it rolls the pod.
	// +optional
	TrustCertIssuer bool `json:"trustCertIssuer,omitempty"`

	// certIssuerType is the kind of certIssuer.
	// +kubebuilder:default:="ClusterIssuer"
	// +kubebuilder:validation:Enum=ClusterIssuer;Issuer
	// +optional
	CertIssuerType string `json:"certIssuerType,omitempty"`

	// clusterDomain is the cluster's DNS domain. When empty the operator
	// detects it, falling back to cluster.local.
	// +optional
	ClusterDomain string `json:"clusterDomain,omitempty"`

	// networkPolicy creates NetworkPolicies that only let expected clients
	// reach Gitea, its database and its cache.
	// +optional
	NetworkPolicy *NetworkPolicySpec `json:"networkPolicy,omitempty"`

	// storage sets the size of the Gitea and database volumes.
	// +optional
	Storage *GiteaStorageSpec `json:"storage,omitempty"`

	// postgres configures the Postgres operator that runs the database.
	// +optional
	Postgres PostgresSpec `json:"postgres,omitempty"`

	// restore creates the instance from a backup, before the forge first
	// starts: its database, data directory (keeping this instance's app.ini
	// but the backup's secret keys), repositories and object storage. It can
	// only be set when the Gitea is created, and the instance's database must
	// be empty. Once restored the Gitea reports the Restored condition, and
	// removing restore has no effect. Needs objectStorage of type s3, gcs,
	// azure, rook or b2, with the backup in the same provider; for rook, on
	// the same Ceph object store, with its bucket's ObjectBucketClaim in the
	// operator's namespace, where the operator claims backup buckets. A b2
	// backup, such as an offsite one, restores into any of them: the
	// operator gives the restore a B2 key of its own.
	// +optional
	Restore *GiteaRestoreSpec `json:"restore,omitempty"`

	// backup enables backups: the operator creates a backup bucket next to
	// the instance's bucket, lets Gitea write to it, and creates a Backup on
	// schedule. Needs objectStorage of type s3, gcs, azure, rook or b2.
	// +optional
	Backup *GiteaBackupSpec `json:"backup,omitempty"`

	// upgrade configures how a change to image is applied.
	// +optional
	Upgrade *ForgeUpgradeSpec `json:"upgrade,omitempty"`

	// suspend stops every pod of the instance and keeps its data, so a forge
	// that isn't needed for a while costs only its storage. The operator
	// waits for running backups to finish, scales the forge, the MCP server,
	// Anubis and the WAF to zero, then hibernates Valkey and Postgres. The
	// volumes, Secrets, Services, Ingress or routes and certificates are
	// kept, and no scheduled backups run. Setting it back to false starts the
	// database and cache first and then the forge, on the same volumes.
	// While suspended the Ready condition is False with reason Suspended and
	// the Suspended condition is True. Runners and Woodpecker that use the
	// instance aren't stopped: scale them separately.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// mcp runs an MCP server next to the forge, so AI agents reach its
	// issues, pull requests and repositories through tools rather than raw
	// API calls. The server holds no credentials: each request carries the
	// caller's own forge token, whose scopes and repository limits the forge
	// enforces. Changing it rolls the MCP server, not the forge.
	// +optional
	MCP *ForgeMCPSpec `json:"mcp,omitempty"`

	// botProtection puts a challenge proxy between the Ingress or Gateway
	// and the forge's web UI, so AI and other scrapers crawling every
	// commit, blame and diff page don't drive up the forge's load. Git,
	// the API, the registries, Actions runners and OAuth2 clients pass
	// without a challenge.
	// +optional
	BotProtection *BotProtectionSpec `json:"botProtection,omitempty"`

	// waf puts a web application firewall, Coraza with the OWASP Core Rule
	// Set and exclusions tuned for a forge, in front of the forge's HTTP
	// port. See WAFSpec.
	// +optional
	WAF *WAFSpec `json:"waf,omitempty"`
}

// BotProtectionSpec chooses how a forge is protected from scrapers.
type BotProtectionSpec struct {
	// anubis runs Anubis (https://anubis.techaro.lol), a proof-of-work
	// challenge proxy, in front of the forge.
	// +optional
	Anubis *AnubisSpec `json:"anubis,omitempty"`
}

// AnubisSpec runs Anubis as its own Deployment, Service and
// NetworkPolicy, named <name>-anubis. Once its pods are available, the
// Ingress or HTTPRoute sends the forge's HTTP traffic to Anubis, which
// forwards what passes to the forge's Service. Runners, Woodpecker, the MCP
// server and the operator keep reaching the forge directly. With
// spec.networkPolicy, the forge's HTTP port then admits Anubis in place of
// the ingress controller or Gateway. Its signing key, in the Secret
// <name>-anubis-key, is generated once and kept, so a passed challenge
// stays valid across pod restarts. With spec.tls, anvil's TLS proxy serves
// Anubis's port with a certificate from spec.certIssuer, and Anubis
// verifies the forge's certificate. Changing it rolls Anubis, not the
// forge.
// +kubebuilder:validation:XValidation:rule="!has(self.replicas) || self.replicas == 1 || has(self.policyFrom)",message="more than one replica needs policyFrom with a shared store, such as valkey"
type AnubisSpec struct {
	// enabled runs Anubis; disabling it sends traffic back to the forge
	// and deletes Anubis's objects.
	// +required
	Enabled bool `json:"enabled"`

	// image is the Anubis image. Defaults to the release this operator
	// version is tested with.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Image string `json:"image,omitempty"`

	// replicas is the number of Anubis pods. Anubis keeps the challenges it
	// issued in its store, which in the default policy is the pod's
	// memory, so a challenge answered at another pod fails. More than one
	// replica needs policyFrom with a store the pods share. Defaults to 1.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// resources for the Anubis container.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// policyFrom is a ConfigMap in this namespace holding an Anubis bot
	// policy, which replaces the operator's. The operator's policy lets
	// the forge's git, API, LFS, registry, feed, go-get and OAuth2 routes
	// through, then applies Anubis's default rules. Those routes are in
	// /etc/anubis/policy/forge.yaml, so a policy that starts its bots with
	// "- import: /etc/anubis/policy/forge.yaml" keeps them. Editing the
	// ConfigMap rolls Anubis.
	// +optional
	PolicyFrom *AnubisPolicySource `json:"policyFrom,omitempty"`

	// serveRobotsTxt has Anubis answer /robots.txt with its own, which
	// disallows every crawler, search engines included. Unset, /robots.txt
	// is the forge's: its default, or custom/public/robots.txt mounted
	// with extraVolumes and extraVolumeMounts.
	// +optional
	ServeRobotsTxt bool `json:"serveRobotsTxt,omitempty"`
}

// AnubisPolicySource selects the ConfigMap key holding an Anubis policy.
type AnubisPolicySource struct {
	// name of the ConfigMap.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`

	// key holding the policy, in YAML or JSON. Defaults to botPolicy.yaml.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Key string `json:"key,omitempty"`
}

// ForgeMCPSpec configures a forge's MCP server: gitea-mcp in stateless HTTP
// mode, which serves Gitea and Forgejo alike. Its Deployment, Service and
// NetworkPolicy are named <name>-mcp, and it answers at
// http://<name>-mcp.<namespace>.svc/mcp.
type ForgeMCPSpec struct {
	// enabled runs the server; disabling it deletes the server's objects.
	// +required
	Enabled bool `json:"enabled"`

	// image is the gitea-mcp image. Defaults to the release this operator
	// version is tested with. The server is run as /app/gitea-mcp, where
	// gitea-mcp's own images put it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Image string `json:"image,omitempty"`

	// replicas is the number of server pods. The server keeps no state
	// between requests, so any pod can answer any request. Defaults to 1.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// resources for the server's container.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// readOnly exposes only the tools that read. A write-capable server
	// lets a caller do nothing its token doesn't already allow, so this
	// limits what agents can do through the server, not what their tokens
	// can.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`

	// clientsFrom selects the pods that may call the server, as
	// NetworkPolicy peers. The job and runner pods of Runners that
	// register with this forge are always admitted. A request without a
	// token acts anonymously and can read whatever the forge shows
	// signed-out visitors, so the server's NetworkPolicy, which this
	// feeds, is always created, whatever spec.networkPolicy says.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ClientsFrom []netv1.NetworkPolicyPeer `json:"clientsFrom,omitempty"`
}

// ForgeUpgradeSpec configures how a change to a forge's image is applied.
// Forges migrate their database when they start, and can't migrate it back,
// so the operator holds the pod on the image it last ran (status.image)
// when the new image is an older release of the same forge, or a change
// the forge can't migrate: Forgejo to Gitea, or Gitea to a Forgejo that
// doesn't read its database. Annotating the forge with
// hyperspike.io/allow-image set to the new image lets that image through
// on purpose.
type ForgeUpgradeSpec struct {
	// backup takes a Backup, named <name>-pre-upgrade-<version>, of the
	// forge as it runs before rolling the pod onto a new image, and waits
	// for it to complete. It is only taken when spec.backup is set, and,
	// like Backups you create, isn't counted or deleted by
	// spec.backup.keep. false rolls the pod without one.
	// +kubebuilder:default:=true
	// +optional
	Backup *bool `json:"backup,omitempty"`
}

// GiteaRestoreSpec names the backup a new Gitea is restored from.
// +kubebuilder:validation:XValidation:rule="has(self.backup) != has(self.source)",message="set one of backup or source"
type GiteaRestoreSpec struct {
	// backup is a completed Backup in this namespace. Restoring into the
	// same forge (Gitea or Forgejo) at the backup's version or newer is
	// supported; the forge migrates the database when it starts.
	// +optional
	Backup string `json:"backup,omitempty"`

	// source is where a backup's files are, for restoring when its Backup no
	// longer exists, e.g. into a new cluster: a Backup's
	// status.destination. The path is the Backup's name followed by "/".
	// +optional
	Source *BackupDestination `json:"source,omitempty"`
}

// GiteaBackupSpec configures backups of a Gitea instance. A backup holds what
// "gitea dump" and "forgejo dump" do (the database, app.ini, the data
// directory, repositories, LFS, attachments and packages) plus the avatars
// and Actions logs and artifacts kept in object storage, which the dump
// commands leave out. Logs, indexers, queues, sessions and repository
// archives aren't backed up; Gitea rebuilds them.
//
// Backups go to the bucket forge-operator-backup-<name>-<namespace>-<uid>
// (gitea-operator-backup-... for a Gitea whose storage predates the rename
// to forge-operator), encrypted like the instance's bucket. Gitea can write and read it but not
// delete from it; the operator deletes the files of Backups past keep. The
// bucket and its backups are kept when the Gitea is deleted. On rook the
// backup bucket is claimed by an ObjectBucketClaim of the same name in the
// operator's namespace, out of the Gitea's reach, and a bucket policy lets
// the Gitea's gateway user write it.
//
// offsite adds a second series of backups, in another provider.
type GiteaBackupSpec struct {
	// schedule is a cron expression for when to take backups, in UTC unless
	// it starts with CRON_TZ=<zone>, e.g. "0 3 * * *". Empty means backups
	// are only taken when you create a Backup.
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// keep is how many scheduled backups to keep, counting completed ones:
	// older scheduled Backups, and their files, are deleted. Backups you
	// create yourself aren't counted or deleted.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default:=7
	// +optional
	Keep int32 `json:"keep,omitempty"`

	// suspend stops scheduling backups, leaving existing ones in place.
	// It suspends offsite backups too.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// offsite writes a second series of Backups, with spec.offsite set, to
	// object storage of another provider than objectStorage's, so that
	// losing the forge's provider or cluster doesn't lose its backups.
	// +optional
	Offsite *OffsiteBackupSpec `json:"offsite,omitempty"`
}

// OffsiteBackupSpec is where and when a forge's offsite backups are
// written. The operator creates the bucket
// forge-operator-backup-<name>-<namespace>-<uid> in the offsite provider,
// and an identity of the forge there that can write and read the bucket but
// not delete from it, whose key, rotated weekly, it keeps in the
// <name>-offsite-key Secret for anvil. The bucket and its backups are kept
// when the forge is deleted; the identity isn't.
type OffsiteBackupSpec struct {
	// type of the offsite object storage: b2, Backblaze B2, with the
	// operator's B2 key (see docs/object-storage/b2.md).
	// +kubebuilder:validation:Enum=b2
	// +required
	Type string `json:"type"`

	// region of the offsite bucket: for b2 the B2 account's region, such as
	// us-west-004.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Region string `json:"region"`

	// schedule is a cron expression for offsite backups, as
	// spec.backup.schedule. Empty means spec.backup.schedule's; with both
	// empty, offsite backups are only taken when you create a Backup with
	// spec.offsite set.
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// keep is how many scheduled offsite backups to keep, counting
	// completed ones, as spec.backup.keep.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default:=7
	// +optional
	Keep int32 `json:"keep,omitempty"`
}

// ProxySpec is the egress proxy a forge's outbound HTTP goes through. The
// URLs are in the pod's spec, so they can't hold credentials: use a proxy
// that admits the forge by its address, or another means of
// authentication.
// +kubebuilder:validation:XValidation:rule="has(self.http) || has(self.https)",message="set http, https or both"
type ProxySpec struct {
	// http is the proxy for http:// URLs, such as http://proxy.corp:3128.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^@/\s]+/?$`
	// +optional
	HTTP string `json:"http,omitempty"`

	// https is the proxy for https:// URLs, often the same as http.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^@/\s]+/?$`
	// +optional
	HTTPS string `json:"https,omitempty"`

	// noProxy are more hosts reached directly: a host name, a domain with a
	// leading dot for its subdomains, an IP address or a CIDR. The cluster's
	// Service domain, the Kubernetes API, localhost and 127.0.0.1 are always
	// added. Add hosts the forge reaches by a short name, or by a Pod or
	// Service IP, which those don't cover.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[^,\s]+$`
	// +optional
	NoProxy []string `json:"noProxy,omitempty"`
}

// NetworkPolicySpec configures the NetworkPolicies for a Gitea instance. They
// restrict ingress only: Gitea keeps its egress for mirrors, migrations and
// webhooks. Policies select pods; the cluster's CNI must enforce them.
//
// With them enabled:
//   - Gitea's HTTP port accepts the ingress controller or Gateway
//     (ingressFrom), this Forge's runners and Woodpeckers (see
//     clientScope), this operator's namespace and clientsFrom.
//   - Gitea's SSH port accepts runners and clientsFrom, plus ingressFrom
//     with spec.gateway.ssh, or everyone when externalSSH is set (the
//     LoadBalancer's clients are outside the cluster).
//   - Postgres and Valkey accept Gitea, their own cluster's pods (replication)
//     and the operators that manage them (operatorsFrom); Postgres also
//     accepts this Forge's Woodpeckers.
//   - With prometheus set, metrics ports accept metricsFrom.
type NetworkPolicySpec struct {
	// enabled creates the policies; disabling it deletes them.
	// +required
	Enabled bool `json:"enabled"`

	// ingressFrom selects the ingress controller, or the Gateway
	// implementation's proxies with spec.gateway, which reach Gitea's HTTP
	// port (and its SSH port with spec.gateway.ssh). Defaults by
	// spec.ingress.className: the ingress-nginx namespace for nginx, and
	// namespaces labeled network.openshift.io/policy-group: ingress for
	// openshift-default. Other classes and spec.gateway have no default; set
	// it, or the Ingress or Gateway can't reach Gitea.
	// +listType=atomic
	// +optional
	IngressFrom []netv1.NetworkPolicyPeer `json:"ingressFrom,omitempty"`

	// clientScope chooses which runner and Woodpecker pods are admitted.
	// Forge admits only pods labeled hyperspike.io/role and with this
	// Forge's hyperspike.io/instance and hyperspike.io/instance-namespace
	// labels, in the namespaces holding Runners or Woodpeckers that work
	// for it. Cluster admits any pod labeled hyperspike.io/role: runner or
	// woodpecker, in any namespace: it keeps Runners with spec.remote or a
	// connection that point at this Forge working without clientsFrom, but
	// also admits every CI job pod in the cluster. Unset, a Forge created
	// with this release or later uses Forge, and one that existed before
	// keeps Cluster, which its runners relied on; status.clientScope
	// reports which.
	// +kubebuilder:validation:Enum=Forge;Cluster
	// +optional
	ClientScope NetworkPolicyClientScope `json:"clientScope,omitempty"`

	// clientsFrom selects other in-cluster clients of Gitea's HTTP and SSH
	// ports, such as CI systems.
	// +listType=atomic
	// +optional
	ClientsFrom []netv1.NetworkPolicyPeer `json:"clientsFrom,omitempty"`

	// operatorsFrom selects the operators that manage the database and cache,
	// which connect to the pods they manage. Defaults to the postgres-operator
	// (Zalando) or cnpg-system (CNPG) namespace, and valkey-operator-system.
	// +listType=atomic
	// +optional
	OperatorsFrom []netv1.NetworkPolicyPeer `json:"operatorsFrom,omitempty"`

	// metricsFrom selects Prometheus, which scrapes metrics when
	// spec.prometheus is set. Defaults to every namespace, for the metrics
	// ports only.
	// +listType=atomic
	// +optional
	MetricsFrom []netv1.NetworkPolicyPeer `json:"metricsFrom,omitempty"`
}

// NetworkPolicyClientScope chooses which runner and Woodpecker pods a
// Forge's NetworkPolicies admit.
type NetworkPolicyClientScope string

const (
	// ClientScopeForge admits only the Forge's own runners and Woodpeckers,
	// from the namespaces of the objects that run them.
	ClientScopeForge NetworkPolicyClientScope = "Forge"
	// ClientScopeCluster admits any runner or Woodpecker pod in the
	// cluster, as before the Forge scope existed.
	ClientScopeCluster NetworkPolicyClientScope = "Cluster"
)

// GiteaStorageSpec sets volume sizes. A size can grow after creation when the
// volume's StorageClass allows expansion; it can't shrink. A size that can't
// be applied is reported as a Warning event on the Gitea.
type GiteaStorageSpec struct {
	// giteaSize is the size of the Gitea data volume (repositories,
	// attachments, LFS). Defaults to 50Gi.
	// +optional
	GiteaSize *resource.Quantity `json:"giteaSize,omitempty"`

	// databaseSize is the size of each Postgres instance's volume. Defaults
	// to 15Gi.
	// +optional
	DatabaseSize *resource.Quantity `json:"databaseSize,omitempty"`

	// whenDeleted says what happens to the Gitea data volume, which holds the
	// repositories, when the Gitea is deleted. Retain (the default) keeps the
	// PersistentVolumeClaim, data-<name>-0, for you to delete or reuse: a
	// Gitea of the same name in the namespace picks it up again. Delete
	// deletes it with the instance. The database's volumes go with the
	// database either way.
	// +kubebuilder:validation:Enum=Retain;Delete
	// +optional
	WhenDeleted VolumeDeletePolicy `json:"whenDeleted,omitempty"`
}

// VolumeDeletePolicy says whether a volume is kept or deleted with its owner.
type VolumeDeletePolicy string

const (
	// VolumeRetain keeps the volume.
	VolumeRetain VolumeDeletePolicy = "Retain"
	// VolumeDelete deletes the volume.
	VolumeDelete VolumeDeletePolicy = "Delete"
)

// Counting the keys zalando takes keeps the rules within CEL's cost budget,
// which iterating the unbounded resource maps exceeds.
// +kubebuilder:validation:XValidation:rule="!has(self.resources) || (has(self.provider) && self.provider == 'cnpg') || !has(self.resources.requests) || size(self.resources.requests) == ('cpu' in self.resources.requests ? 1 : 0) + ('memory' in self.resources.requests ? 1 : 0) + ('hugepages-2Mi' in self.resources.requests ? 1 : 0) + ('hugepages-1Gi' in self.resources.requests ? 1 : 0)",message="the zalando provider takes cpu, memory, hugepages-2Mi and hugepages-1Gi requests only"
// +kubebuilder:validation:XValidation:rule="!has(self.resources) || (has(self.provider) && self.provider == 'cnpg') || !has(self.resources.limits) || size(self.resources.limits) == ('cpu' in self.resources.limits ? 1 : 0) + ('memory' in self.resources.limits ? 1 : 0) + ('hugepages-2Mi' in self.resources.limits ? 1 : 0) + ('hugepages-1Gi' in self.resources.limits ? 1 : 0)",message="the zalando provider takes cpu, memory, hugepages-2Mi and hugepages-1Gi limits only"
type PostgresSpec struct {
	// provider is the Postgres operator that runs the database.
	// +kubebuilder:default:="zalando"
	// +kubebuilder:validation:Enum=zalando;cnpg
	// +optional
	Provider string `json:"provider,omitempty"`

	// instances is the number of Postgres instances: a primary and
	// instances-1 replicas. Defaults to 2. Changing it scales the database
	// online. With 1 instance there is no replica to fail over to; the cnpg
	// Cluster then has no PodDisruptionBudget, so node drains go through,
	// while the zalando provider's budget keeps the primary from being
	// evicted unless its operator's enable_pod_disruption_budget is off.
	// +kubebuilder:default:=2
	// +kubebuilder:validation:Minimum=1
	// +optional
	Instances int32 `json:"instances,omitempty"`

	// resources for each Postgres instance. Unset, an instance requests 10m
	// CPU and 128Mi memory and is limited to 1500m CPU and 1280Mi memory.
	// The zalando provider takes cpu, memory and hugepages only; a cpu or
	// memory request or limit left out there is the default above, raised
	// to the request or lowered to the limit given. Changing them rolls the
	// database's pods.
	// +kubebuilder:validation:XValidation:rule="!has(self.claims)",message="resource claims are not supported"
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.credentials) || self.credentials == 'accessKey' || (self.credentials in ['irsa', 'podIdentity'] && has(self.type) && self.type == 's3') || (self.credentials == 'webIdentity' && has(self.type) && self.type == 'b2')",message="irsa and podIdentity need type s3, and webIdentity type b2"
// +kubebuilder:validation:XValidation:rule="!has(self.type) || self.type != 'b2' || has(self.region)",message="b2 needs a region"
// +kubebuilder:validation:XValidation:rule="!has(self.type) || self.type != 'b2' || !has(self.kmsKey)",message="b2 buckets are encrypted with SSE-B2; kmsKey isn't supported"
// +kubebuilder:validation:XValidation:rule="!has(self.roleArn) || (has(self.credentials) && self.credentials != 'accessKey')",message="roleArn needs credentials irsa or podIdentity"
// +kubebuilder:validation:XValidation:rule="!has(self.type) || self.type != 'azure' || has(self.region)",message="azure needs a region"
// +kubebuilder:validation:XValidation:rule="(has(self.type) && self.type == 'rook') == has(self.storageClassName)",message="type rook needs a storageClassName, and only rook takes one"
// +kubebuilder:validation:XValidation:rule="!has(self.type) || self.type != 'rook' || !has(self.kmsKey)",message="rook buckets aren't encrypted with kmsKey; encryption is the Ceph object store's"
// +kubebuilder:validation:XValidation:rule="!has(self.type) || self.type != 'rook' || !has(self.endpoint)",message="rook takes its endpoint from the ObjectBucketClaim"
type ObjectSpec struct {
	// type of object storage. azure is Azure Blob Storage, which only Gitea
	// supports, not Forgejo. rook is a Ceph RADOS Gateway bucket, claimed
	// through an ObjectBucketClaim of storageClassName. b2 is Backblaze B2,
	// managed through its S3-compatible and IAM APIs.
	// +kubebuilder:default:="minio"
	// +kubebuilder:validation:Enum=minio;gcs;s3;azure;rook;b2
	// +optional
	Type string `json:"type,omitempty"`

	// endpoint of the object storage, when not the provider's default. For
	// azure it is the storage account's full blob endpoint URL, for clouds
	// other than Azure's public one. rook can't set it: the gateway's host
	// and port come from the ObjectBucketClaim's ConfigMap.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// storageClassName is the StorageClass of the ObjectBucketClaims the
	// operator makes for type rook: one whose provisioner is Rook's bucket
	// provisioner, <operator namespace>.ceph.rook.io/bucket. Its
	// reclaimPolicy decides whether deleting the Gitea deletes its bucket.
	// Required for rook, and only taken by it; it can't be changed.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storageClassName is immutable"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// region of the bucket. For azure it is the storage account's location,
	// such as westeurope, and is required. For b2 it is the B2 account's
	// region, such as us-west-004, and is required: B2 makes an account's
	// buckets only there.
	// +optional
	Region string `json:"region,omitempty"`

	// kmsKey is the customer-managed key that encrypts the bucket the operator
	// creates: for s3 a KMS key ID, ARN or alias in the bucket's region, for gcs
	// a Cloud KMS key name (projects/P/locations/L/keyRings/R/cryptoKeys/K) in
	// the bucket's location, for azure a Key Vault key identifier
	// (https://V.vault.azure.net/keys/K, optionally with a version to pin).
	// When empty the operator creates a key for the bucket, and schedules it
	// for deletion when the bucket is deleted. A gcs key you supply must grant
	// the project's Cloud Storage service agent
	// roles/cloudkms.cryptoKeyEncrypterDecrypter; an azure key's vault must
	// grant the operator's encryption identity Key Vault Crypto Service
	// Encryption User. It applies to buckets created after it is set; minio
	// ignores it.
	// +optional
	KMSKey string `json:"kmsKey,omitempty"`

	// credentials is how Gitea authenticates to the bucket. accessKey gives it
	// an IAM user (s3), a service account (gcs) or a storage account key
	// (azure) in the <name>-object Secret, rotated weekly; for rook, the key
	// of the gateway user Rook made for the claim, in the Secret named for
	// the bucket, which Rook doesn't rotate; for b2, a B2 IAM user's key,
	// rotated weekly. irsa and podIdentity (s3 only) instead let Gitea's
	// ServiceAccount assume an IAM role, through IRSA or EKS Pod Identity,
	// so no key exists; podIdentity needs the operator's
	// --eks-cluster-name. webIdentity (b2 only, and Gitea only, not
	// Forgejo) lets Gitea trade its ServiceAccount token at B2's STS for a
	// B2 IAM role's credentials; the cluster's OIDC issuer must be
	// reachable from the internet.
	// +kubebuilder:validation:Enum=accessKey;irsa;podIdentity;webIdentity
	// +kubebuilder:default:=accessKey
	// +optional
	Credentials string `json:"credentials,omitempty"`

	// roleArn is an existing IAM role for irsa, podIdentity or webIdentity
	// (a B2 IAM role). When empty the
	// operator creates a role that can use only this Gitea's bucket and key,
	// and deletes it with the bucket. A role you supply must trust Gitea's
	// ServiceAccount and grant the bucket itself.
	// +kubebuilder:validation:Pattern=`^arn:aws[a-z-]*:iam::[0-9]{12}:role/.+$`
	// +optional
	RoleARN string `json:"roleArn,omitempty"`
}

// ConfigSection holds settings for one app.ini section.
// +kubebuilder:validation:XValidation:rule="!self.section.matches('(?i)_0x[0-9a-f]+_') && self.settings.all(k, k.matches('^[A-Za-z0-9]+(_[A-Za-z0-9]+)*$') && !k.matches('(?i)_0x[0-9a-f]+_'))",message="sections and keys are letters, digits and single inner underscores, without _0X.._ escapes"
// +kubebuilder:validation:XValidation:rule="!self.section.lowerAscii().startsWith('queue.') || self.settings.all(k, !(k.upperAscii() in ['TYPE', 'CONN_STR']))",message="the operator owns TYPE and CONN_STR in [queue.*]"
// +kubebuilder:validation:XValidation:rule="!(self.section.lowerAscii() in ['database', 'storage']) && !self.section.lowerAscii().startsWith('storage.')",message="the operator owns [database], [storage] and [storage.*]"
// +kubebuilder:validation:XValidation:rule="self.settings.all(k, k.upperAscii() != 'STORAGE_TYPE' && !k.upperAscii().startsWith('MINIO_') && !k.upperAscii().startsWith('AZURE_BLOB_'))",message="the operator owns STORAGE_TYPE, MINIO_* and AZURE_BLOB_* settings; use spec.objectStorage"
// +kubebuilder:validation:XValidation:rule="!(self.section.lowerAscii() in ['default', 'server', 'security', 'oauth2', 'repository', 'cache', 'session', 'queue', 'indexer']) || self.settings.all(k, !(k.upperAscii() in {'default': ['RUN_USER', 'WORK_PATH'], 'server': ['APP_DATA_PATH', 'DOMAIN', 'ROOT_URL', 'LOCAL_ROOT_URL', 'HTTP_ADDR', 'HTTP_PORT', 'PROTOCOL', 'REDIRECT_OTHER_PORT', 'SSH_DOMAIN', 'SSH_PORT', 'SSH_LISTEN_HOST', 'SSH_LISTEN_PORT', 'START_SSH_SERVER', 'DISABLE_SSH', 'CERT_FILE', 'KEY_FILE', 'LFS_JWT_SECRET', 'LFS_JWT_SECRET_URI'], 'security': ['INSTALL_LOCK', 'SECRET_KEY', 'SECRET_KEY_URI', 'INTERNAL_TOKEN', 'INTERNAL_TOKEN_URI'], 'oauth2': ['JWT_SECRET', 'JWT_SECRET_URI'], 'repository': ['ROOT'], 'cache': ['ADAPTER', 'HOST'], 'session': ['PROVIDER', 'PROVIDER_CONFIG'], 'queue': ['TYPE', 'CONN_STR'], 'indexer': ['ISSUE_INDEXER_TYPE', 'ISSUE_INDEXER_CONN_STR', 'ISSUE_INDEXER_HOST', 'ISSUE_INDEXER_PROTOCOL', 'ISSUE_INDEXER_USER', 'ISSUE_INDEXER_PASSWD', 'ISSUE_INDEXER_PASSWD_URI', 'REPO_INDEXER_ENABLED', 'REPO_INDEXER_TYPE', 'REPO_INDEXER_CONN_STR']}[self.section.lowerAscii()]))",message="config sets a key the operator owns"
type ConfigSection struct {
	// section of app.ini, e.g. service or cron.update_checker; DEFAULT is
	// the root section.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]+(_[A-Za-z0-9]+)*([.-][A-Za-z0-9]+(_[A-Za-z0-9]+)*)*$`
	// +required
	Section string `json:"section"`

	// settings maps keys in the section to their values. Values can't
	// contain a line break or start or end with whitespace.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=128
	// +required
	Settings map[string]string `json:"settings"`
}

// ConfigFromSource sets one app.ini value from a Secret.
// +kubebuilder:validation:XValidation:rule="!self.section.matches('(?i)_0x[0-9a-f]+_') && !self.key.matches('(?i)_0x[0-9a-f]+_')",message="sections and keys can't hold _0X.._ escapes"
// +kubebuilder:validation:XValidation:rule="!self.section.lowerAscii().startsWith('queue.') || !(self.key.upperAscii() in ['TYPE', 'CONN_STR'])",message="the operator owns TYPE and CONN_STR in [queue.*]"
// +kubebuilder:validation:XValidation:rule="!(self.section.lowerAscii() in ['database', 'storage']) && !self.section.lowerAscii().startsWith('storage.')",message="the operator owns [database], [storage] and [storage.*]"
// +kubebuilder:validation:XValidation:rule="self.key.upperAscii() != 'STORAGE_TYPE' && !self.key.upperAscii().startsWith('MINIO_') && !self.key.upperAscii().startsWith('AZURE_BLOB_')",message="the operator owns STORAGE_TYPE, MINIO_* and AZURE_BLOB_* settings; use spec.objectStorage"
// +kubebuilder:validation:XValidation:rule="!(self.section.lowerAscii() in ['default', 'server', 'security', 'oauth2', 'repository', 'cache', 'session', 'queue', 'indexer']) || !(self.key.upperAscii() in {'default': ['RUN_USER', 'WORK_PATH'], 'server': ['APP_DATA_PATH', 'DOMAIN', 'ROOT_URL', 'LOCAL_ROOT_URL', 'HTTP_ADDR', 'HTTP_PORT', 'PROTOCOL', 'REDIRECT_OTHER_PORT', 'SSH_DOMAIN', 'SSH_PORT', 'SSH_LISTEN_HOST', 'SSH_LISTEN_PORT', 'START_SSH_SERVER', 'DISABLE_SSH', 'CERT_FILE', 'KEY_FILE', 'LFS_JWT_SECRET', 'LFS_JWT_SECRET_URI'], 'security': ['INSTALL_LOCK', 'SECRET_KEY', 'SECRET_KEY_URI', 'INTERNAL_TOKEN', 'INTERNAL_TOKEN_URI'], 'oauth2': ['JWT_SECRET', 'JWT_SECRET_URI'], 'repository': ['ROOT'], 'cache': ['ADAPTER', 'HOST'], 'session': ['PROVIDER', 'PROVIDER_CONFIG'], 'queue': ['TYPE', 'CONN_STR'], 'indexer': ['ISSUE_INDEXER_TYPE', 'ISSUE_INDEXER_CONN_STR', 'ISSUE_INDEXER_HOST', 'ISSUE_INDEXER_PROTOCOL', 'ISSUE_INDEXER_USER', 'ISSUE_INDEXER_PASSWD', 'ISSUE_INDEXER_PASSWD_URI', 'REPO_INDEXER_ENABLED', 'REPO_INDEXER_TYPE', 'REPO_INDEXER_CONN_STR']}[self.section.lowerAscii()])",message="configFrom sets a key the operator owns"
type ConfigFromSource struct {
	// section of app.ini, e.g. mailer or cron.update_checker; DEFAULT is
	// the root section.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]+(_[A-Za-z0-9]+)*([.-][A-Za-z0-9]+(_[A-Za-z0-9]+)*)*$`
	// +required
	Section string `json:"section"`

	// key within the section, e.g. PASSWD. It is upper-cased.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]+(_[A-Za-z0-9]+)*$`
	// +required
	Key string `json:"key"`

	// secretKeyRef selects the Secret key in the Gitea's namespace that
	// holds the value. The value can't contain a line break or start or end
	// with whitespace. When optional and missing, the key is left unset.
	// +required
	SecretKeyRef corev1.SecretKeySelector `json:"secretKeyRef"`
}

// IndexerSpec picks Gitea's search backends. Meilisearch and Elasticsearch
// are external services the user runs; their address is read from url.
// bleve keeps its index on the data volume. Indexes aren't backed up: the
// forge rebuilds them.
// +kubebuilder:validation:XValidation:rule="has(self.url) == ((has(self.issues) && self.issues in ['meilisearch', 'elasticsearch']) || (has(self.code) && self.code == 'elasticsearch'))",message="url is needed, and only allowed, when issues is meilisearch or elasticsearch, or code is elasticsearch"
// +kubebuilder:validation:XValidation:rule="!has(self.issues) || !has(self.code) || self.issues != 'meilisearch' || self.code != 'elasticsearch'",message="issues on meilisearch and code on elasticsearch need two services, but url names one"
// +kubebuilder:validation:XValidation:rule="!has(self.url) || !has(self.url.optional) || !self.url.optional",message="url can't be optional: the backends need it"
type IndexerSpec struct {
	// issues is the issue search backend: db (searching the database),
	// bleve, meilisearch or elasticsearch.
	// +kubebuilder:validation:Enum=db;bleve;meilisearch;elasticsearch
	// +kubebuilder:default:="db"
	// +optional
	Issues string `json:"issues,omitempty"`

	// code is the code search backend: off, bleve or elasticsearch.
	// +kubebuilder:validation:Enum=off;bleve;elasticsearch
	// +kubebuilder:default:="off"
	// +optional
	Code string `json:"code,omitempty"`

	// url references a Secret key holding the search service's URL, e.g.
	// http://elastic:password@elasticsearch.search.svc:9200 or
	// http://:masterkey@meilisearch.search.svc:7700. It can carry
	// credentials, so it's read from a Secret, which is watched: changing it
	// rolls the Gitea pod.
	// +optional
	URL *corev1.SecretKeySelector `json:"url,omitempty"`
}

// SigningSpec configures the key the forge signs its own commits with.
type SigningSpec struct {
	// format of the key: ssh or openpgp. SSH signing needs Gitea 1.25 or
	// later; every supported Forgejo release has it.
	// +kubebuilder:validation:Enum=ssh;openpgp
	// +kubebuilder:default:="ssh"
	// +optional
	Format string `json:"format,omitempty"`

	// secretRef references a Secret key holding the private key, without a
	// passphrase: an OpenSSH private key for ssh, or an armored OpenPGP
	// secret key for openpgp. Unset, the operator generates an Ed25519 key.
	// The Secret is watched: changing it rolls the Gitea pod. While it
	// can't be used, the pod keeps the key it signs with and SigningReady
	// is False.
	// +optional
	SecretRef *corev1.SecretKeySelector `json:"secretRef,omitempty"`

	// name the forge commits as. Defaults to the OpenPGP key's user ID, or
	// to Gitea or Forgejo.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^\S([^\r\n]*\S)?$`
	// +optional
	Name string `json:"name,omitempty"`

	// email the forge commits as. Defaults to the OpenPGP key's user ID,
	// or to noreply@ the instance's host.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=254
	// +kubebuilder:validation:Pattern=`^[^\s@]+@[^\s@]+$`
	// +optional
	Email string `json:"email,omitempty"`
}

// SMTPSpec configures Gitea's mailer.
// +kubebuilder:validation:XValidation:rule="has(self.user) == has(self.password)",message="user and password must be set together"
type SMTPSpec struct {
	// host of the SMTP server, without a port.
	// +kubebuilder:validation:MinLength=1
	// +required
	Host string `json:"host"`

	// port of the SMTP server. Defaults to 465 for smtps, 587 for
	// smtp+starttls and 25 for smtp.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// protocol used to talk to the server: smtps (implicit TLS),
	// smtp+starttls, or smtp (unencrypted).
	// +kubebuilder:validation:Enum=smtp;smtps;smtp+starttls
	// +kubebuilder:default:="smtp+starttls"
	// +optional
	Protocol string `json:"protocol,omitempty"`

	// from address of outgoing mail, e.g. "Gitea <gitea@example.com>".
	// +kubebuilder:validation:MinLength=1
	// +required
	From string `json:"from"`

	// user references a Secret key holding the SMTP username. Omit both user
	// and password for servers that don't require authentication.
	// +optional
	User *corev1.SecretKeySelector `json:"user,omitempty"`

	// password references a Secret key holding the SMTP password.
	// +optional
	Password *corev1.SecretKeySelector `json:"password,omitempty"`

	// skipVerify disables verification of the server's TLS certificate.
	// +optional
	SkipVerify bool `json:"skipVerify,omitempty"`

	// notifyMail enables email notifications to users (watched repos,
	// mentions, reviews). Defaults to true.
	// +optional
	NotifyMail *bool `json:"notifyMail,omitempty"`
}

// SSHServiceSpec configures the LoadBalancer Service that exposes SSH.
type SSHServiceSpec struct {
	// annotations added to the Service, e.g. to request a specific address
	// from MetalLB or a cloud load balancer.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// loadBalancerClass selects the load balancer implementation. It can only
	// be set when the Service is created.
	// +optional
	LoadBalancerClass *string `json:"loadBalancerClass,omitempty"`

	// loadBalancerIP requests a specific IP from load balancers that support
	// it, giving the instance a stable public address.
	// +optional
	LoadBalancerIP string `json:"loadBalancerIP,omitempty"`

	// loadBalancerSourceRanges restricts which client CIDRs can reach SSH.
	// +listType=atomic
	// +optional
	LoadBalancerSourceRanges []string `json:"loadBalancerSourceRanges,omitempty"`

	// externalTrafficPolicy of the Service. Local preserves client source IPs
	// and only routes to nodes running Gitea.
	// +kubebuilder:validation:Enum=Cluster;Local
	// +optional
	ExternalTrafficPolicy corev1.ServiceExternalTrafficPolicy `json:"externalTrafficPolicy,omitempty"`
}

// GatewaySpec routes external traffic to Gitea through Gateway API Gateways
// that already exist; the operator creates the routes, not the Gateways. TLS
// terminates on the Gateway's listener: its certificate is the Gateway
// owner's to provide, or the operator's to request with certificate. With
// spec.tls, Gitea serves HTTPS on its Service, and the operator creates a
// BackendTLSPolicy (Gateway API v1.4+) so the Gateway verifies Gitea's
// certificate against the issuer's CA. The routes' and policy's acceptance
// is reported in the GatewayReady condition.
type GatewaySpec struct {
	// parentRefs are the Gateways, or Gateway listeners (sectionName), the
	// HTTPRoute attaches to. A Gateway in another namespace must allow
	// routes from this one in its listener's allowedRoutes.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +required
	ParentRefs []gwv1.ParentReference `json:"parentRefs"`

	// host is the external hostname of the instance. It sets the HTTPRoute's
	// hostname and Gitea's ROOT_URL, DOMAIN and (unless sshHostname is set)
	// SSH_DOMAIN.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:example:=git.example.com
	// +required
	Host string `json:"host"`

	// annotations added to the routes.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// certificate requests a cert-manager Certificate for host, stored in the
	// Secret <name>-gateway-tls in this namespace. Reference that Secret from
	// the Gateways' HTTPS listener (certificateRefs); for Gateways in other
	// namespaces the operator creates a ReferenceGrant allowing it. Unset,
	// the listener's certificate is the Gateway owner's to provide.
	// +optional
	Certificate *CertificateIssuerSpec `json:"certificate,omitempty"`

	// ssh exposes git-over-SSH through a TCPRoute, an alternative to
	// externalSSH. It needs the TCPRoute CRD (standard channel from Gateway
	// API v1.5, experimental before) and a TCP listener on the Gateways.
	// +optional
	SSH *GatewaySSHSpec `json:"ssh,omitempty"`
}

// CertificateIssuerSpec selects the cert-manager issuer of the public
// certificate for spec.ingress or the Gateway listener. It is usually a
// public issuer such as ACME, unlike spec.certIssuer, which signs Gitea's
// in-cluster certificate.
type CertificateIssuerSpec struct {
	// issuer is the name of the cert-manager Issuer or ClusterIssuer.
	// Defaults to spec.certIssuer.
	// +optional
	Issuer string `json:"issuer,omitempty"`

	// issuerKind is ClusterIssuer or Issuer. Defaults to spec.certIssuerType.
	// +kubebuilder:validation:Enum=ClusterIssuer;Issuer
	// +optional
	IssuerKind string `json:"issuerKind,omitempty"`
}

// GatewaySSHSpec configures the TCPRoute that exposes SSH.
type GatewaySSHSpec struct {
	// enabled creates the TCPRoute; disabling it deletes it.
	// +required
	Enabled bool `json:"enabled"`

	// sectionName is the name of the Gateways' TCP listener for SSH. The
	// TCPRoute attaches to that listener on each Gateway in parentRefs.
	// When empty, it attaches to the Gateways as a whole, and their
	// listeners decide whether it binds.
	// +optional
	SectionName string `json:"sectionName,omitempty"`

	// port of the Gateways' SSH listener, advertised in SSH clone URLs.
	// Defaults to 22.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`
}

type IngressSpec struct {
	// host is the instance's external hostname.
	// +kubebuilder:example:=git.local
	// +optional
	Host string `json:"host,omitempty"`

	// annotations added to the Ingress.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// certificate requests a cert-manager Certificate for host into the
	// Secret <name>-ingress-tls, which the Ingress serves. Unset, that Secret
	// is yours to provide, for example through cert-manager's ingress-shim
	// annotations. Not used with className openshift-default, whose router
	// serves its own certificate.
	// +optional
	Certificate *CertificateIssuerSpec `json:"certificate,omitempty"`

	// className is the IngressClass that serves the Ingress. Defaults to
	// "nginx". With "openshift-default", the OpenShift router serves it as
	// an edge Route with the router's default certificate: the TLS section
	// is left out, and when spec.tls is false the
	// route.openshift.io/termination: edge annotation is added (set that
	// annotation yourself to choose another termination).
	// +optional
	ClassName string `json:"className,omitempty"`
}

// ForgeStatus is the observed state of a Gitea or Forgejo instance.
type ForgeStatus struct {
	// observedGeneration is the metadata.generation the controller last
	// reconciled; the conditions describe that spec. It is behind
	// metadata.generation while a spec change hasn't been reconciled yet.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions report the instance's state. "Ready" is True once Gitea's
	// API answers; DatabaseReady, CacheReady and InstanceReady report the
	// parts it waits for.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ready mirrors the Ready condition.
	// It is deprecated in favour of the Ready condition: it is still set,
	// and will be removed in a later release.
	// +required
	Ready bool `json:"ready"`

	// backup reports the instance's backups.
	// +optional
	Backup *GiteaBackupStatus `json:"backup,omitempty"`

	// image is the image the forge's pod last ran ready. Changes to
	// spec.image are checked against it.
	// +optional
	Image string `json:"image,omitempty"`

	// version is the forge release that image is: the one its tag names,
	// or for a tag that doesn't name one release (latest, nightly, 28,
	// a pre-release), the one the forge's API reports.
	// +optional
	Version string `json:"version,omitempty"`

	// host is the external hostname the instance is served at, from
	// spec.gateway.host or spec.ingress.host.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Host string `json:"host,omitempty"`

	// addresses are where host is served, as the forge's Ingress reports
	// in status.loadBalancer.ingress, or the Gateways in
	// spec.gateway.parentRefs report in status.addresses. An agent
	// Runner's job pods are allowed the IP addresses on host's port, since
	// a plain NetworkPolicy can't allow host names. Empty until the
	// ingress controller or Gateway reports one.
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Addresses []ForgeAddress `json:"addresses,omitempty"`

	// clientScope is the spec.networkPolicy.clientScope in effect when it is
	// unset: Forge for a Forge created with this release or later, Cluster
	// for one that existed before it, so upgrading doesn't cut off its
	// runners. Recorded once; set spec.networkPolicy.clientScope to change
	// it.
	// +kubebuilder:validation:Enum=Forge;Cluster
	// +optional
	ClientScope NetworkPolicyClientScope `json:"clientScope,omitempty"`

	// waf reports spec.waf's firewall and the rule set it runs.
	// +optional
	WAF *WAFStatus `json:"waf,omitempty"`
}

// AuditSpec configures the forge's audit log.
type AuditSpec struct {
	// enabled turns the audit log on.
	// +required
	Enabled bool `json:"enabled"`

	// retentionDays is how long events are kept before the forge deletes
	// them, once a day; 0 keeps them forever. Defaults to 30, Gitea's own
	// default. Gitea: [audit] RETENTION_DAYS.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=36500
	// +optional
	RetentionDays *int32 `json:"retentionDays,omitempty"`

	// walKeepSize caps the write-ahead log Postgres keeps for anvil's audit
	// replication slot while anvil is behind or down, so a stopped feed
	// can't fill the database's disk. Past it Postgres drops the slot's WAL
	// and anvil reports the lost changes as a gap event. Defaults to 2Gi.
	// Forgejo only: Postgres max_slot_wal_keep_size.
	// +optional
	WalKeepSize *resource.Quantity `json:"walKeepSize,omitempty"`

	// correlationWindowSeconds is how long anvil holds each change while
	// it waits for the access-log line of the request that made it, which
	// the forge writes when the request finishes. A longer window
	// attributes changes made by slow requests, and delays every event by
	// as much. Defaults to 5. Forgejo only.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=60
	// +optional
	CorrelationWindowSeconds *int32 `json:"correlationWindowSeconds,omitempty"`

	// trustedProxyCIDR is the range the forge's frontends (the ingress
	// controller or Gateway, Anubis and the WAF) connect from, usually the
	// cluster's pod CIDR, such as 10.244.0.0/16. Forgejo then takes the
	// client's address from X-Forwarded-For sent from it, and the audit
	// log records the client rather than the proxy. Defaults to
	// spec.waf.podCIDR; without either, events record the proxy's address,
	// since the operator can't discover the range portably and won't
	// trust spoofable headers from anywhere. Forgejo only.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="must be a CIDR"
	// +optional
	TrustedProxyCIDR string `json:"trustedProxyCIDR,omitempty"`

	// pgaudit also has Postgres log every write to the forge's database by
	// a role other than the forge's, such as someone editing it with psql.
	// With audit enabled Postgres always logs schema and role changes
	// (pgaudit.log 'ddl, role') from every role. This needs a superuser
	// connection once, through a <name>-pgaudit Job: Zalando's postgres
	// user, or on CloudNativePG the Cluster's enableSuperuserAccess. The
	// PGAuditReady condition reports it.
	// +optional
	PGAudit bool `json:"pgaudit,omitempty"`
}

// ForgeAddressType is the kind of a ForgeAddress.
// +kubebuilder:validation:Enum=IPAddress;Hostname
type ForgeAddressType string

const (
	// ForgeAddressIP is an IPv4 or IPv6 address.
	ForgeAddressIP ForgeAddressType = "IPAddress"
	// ForgeAddressHostname is a DNS name, such as an AWS load balancer's.
	ForgeAddressHostname ForgeAddressType = "Hostname"
)

// ForgeAddress is an address the forge's external host is served at.
type ForgeAddress struct {
	// type is IPAddress or Hostname.
	// +required
	Type ForgeAddressType `json:"type"`

	// value is the address.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Value string `json:"value"`
}

// GiteaBackupStatus reports a Gitea's backups.
type GiteaBackupStatus struct {
	// bucket is the bucket backups are written to.
	// +optional
	Bucket string `json:"bucket,omitempty"`

	// lastScheduleTime is when the schedule last created a Backup.
	// +optional
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`

	// lastSuccessfulBackup is the most recent Backup that completed.
	// +optional
	LastSuccessfulBackup string `json:"lastSuccessfulBackup,omitempty"`

	// lastSuccessfulTime is when it completed.
	// +optional
	LastSuccessfulTime *metav1.Time `json:"lastSuccessfulTime,omitempty"`

	// offsite is the state of the offsite backups, while spec.backup.offsite
	// is set.
	// +optional
	Offsite *GiteaOffsiteBackupStatus `json:"offsite,omitempty"`
}

// GiteaOffsiteBackupStatus is the state of a forge's offsite backups.
type GiteaOffsiteBackupStatus struct {
	// bucket is the offsite bucket backups are written to.
	// +optional
	Bucket string `json:"bucket,omitempty"`

	// lastScheduleTime is when the offsite schedule last created a Backup.
	// +optional
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`

	// lastSuccessfulBackup is the most recent offsite Backup that completed.
	// +optional
	LastSuccessfulBackup string `json:"lastSuccessfulBackup,omitempty"`

	// lastSuccessfulTime is when it completed.
	// +optional
	LastSuccessfulTime *metav1.Time `json:"lastSuccessfulTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// Forge is a Gitea or Forgejo instance (spec.image picks which), with its
// database, cache, configuration, ingress or Gateway routes, TLS, object
// storage and backups.
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="Host",type="string",priority=1,JSONPath=".status.host"
// +kubebuilder:printcolumn:name="Rootless",type="boolean",priority=1,JSONPath=".spec.rootless"
// +kubebuilder:printcolumn:name="Image",type="string",priority=1,JSONPath=".status.image"
// +kubebuilder:printcolumn:name="Version",type="string",priority=1,JSONPath=".status.version"
type Forge struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the desired state of the forge.
	// +optional
	Spec ForgeSpec `json:"spec,omitempty"`
	// status is the observed state of the forge.
	// +optional
	Status ForgeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ForgeList is a list of Forge instances.
type ForgeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of Forge instances.
	// +required
	Items []Forge `json:"items"`
}
