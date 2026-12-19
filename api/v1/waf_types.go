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
)

// WAFPlacement is where a forge's web application firewall runs.
// +kubebuilder:validation:Enum=Sidecar;Deployment
type WAFPlacement string

const (
	// WAFSidecar runs the WAF as a container in the forge's pod, in front
	// of the forge's HTTP port, so every HTTP client goes through it.
	WAFSidecar WAFPlacement = "Sidecar"
	// WAFDeployment runs the WAF as its own Deployment and Service, which
	// the Ingress or HTTPRoute targets: external traffic goes through it,
	// and in-cluster clients reach the forge directly.
	WAFDeployment WAFPlacement = "Deployment"
)

// WAFMode is whether the WAF only reports what it would block, or blocks.
// +kubebuilder:validation:Enum=Detect;Block
type WAFMode string

const (
	// WAFDetect logs and counts the requests the rules would block, and
	// forwards them.
	WAFDetect WAFMode = "Detect"
	// WAFBlock refuses them with 403.
	WAFBlock WAFMode = "Block"
)

// WAFRulesStage is where in the rule set a rulesFrom entry loads.
// +kubebuilder:validation:Enum=BeforeCRS;AfterCRS
type WAFRulesStage string

const (
	// WAFBeforeCRS loads before the Core Rule Set, for exclusions: rules
	// with ctl:ruleRemoveById, ctl:ruleRemoveTargetById and their ByTag
	// forms. It can turn off the forge exclusion plugin.
	WAFBeforeCRS WAFRulesStage = "BeforeCRS"
	// WAFAfterCRS loads after the Core Rule Set, for rules of your own,
	// such as a virtual patch for a forge CVE.
	WAFAfterCRS WAFRulesStage = "AfterCRS"
)

// WAFSpec puts forge-waf, a reverse proxy built on Coraza with the OWASP
// Core Rule Set (CRS), in front of the forge's HTTP port. It ships
// exclusions tuned for a forge: git, LFS, packages, the container
// registry, the Actions runner protocol and attachments stream through
// with only their request line and headers inspected, and code in issues,
// pull requests, comments, wiki pages and the web editor doesn't trip
// CRS. In Sidecar placement the forge listens on 127.0.0.1:3001 and the
// WAF takes its HTTP port, terminating TLS with the forge's certificate
// when tls is set; every HTTP client goes through it, including runners,
// the MCP server and the operator. SSH isn't covered. The rule set is the
// ConfigMap <name>-waf-rules, which the operator compiles before writing,
// so an invalid rule never replaces working ones; the WAF reloads it
// without restarting. In Sidecar placement, turning the WAF on or off, or
// changing its image, resources or trustedProxies, rolls the forge's pod;
// in Deployment placement those changes roll only <name>-waf. mode,
// paranoiaLevel, inboundAnomalyThreshold and rulesFrom roll neither.
//
// In Deployment placement the WAF is its own Deployment, Service,
// PodDisruptionBudget and NetworkPolicy, named <name>-waf, which the
// Ingress or HTTPRoute targets once its pods are available. It forwards to
// Anubis when botProtection.anubis serves, and to the forge's Service
// otherwise, verifying the next hop's certificate with spec.tls. Only
// external traffic goes through it; runners, the MCP server, Woodpecker
// and the operator reach the forge directly. The forge trusts
// X-Forwarded-For from podCIDR, so it logs the client's address. Changing
// placement brings the new placement up before the old one is removed.
// +kubebuilder:validation:XValidation:rule="!has(self.replicas) || (has(self.placement) && self.placement == 'Deployment')",message="replicas applies to placement Deployment"
// +kubebuilder:validation:XValidation:rule="!has(self.placement) || self.placement != 'Deployment' || has(self.podCIDR)",message="placement Deployment needs podCIDR"
type WAFSpec struct {
	// enabled runs the WAF; disabling it removes it and gives the forge its
	// HTTP port back, rolling the pod.
	// +required
	Enabled bool `json:"enabled"`

	// placement is where the WAF runs: Sidecar, a container in the forge's
	// pod that every HTTP client goes through, or Deployment, its own pods
	// in front of the forge's Service for external traffic only, which
	// scale and roll apart from the forge. Defaults to Sidecar.
	// +kubebuilder:default:=Sidecar
	// +optional
	Placement WAFPlacement `json:"placement,omitempty"`

	// mode is Detect, which logs and counts what the rules would block and
	// lets it through, or Block, which refuses it with 403. Start with
	// Detect, read the audit log and forge_waf_rule_matches_total, add
	// exclusions, then switch to Block. Defaults to Detect.
	// +kubebuilder:default:=Detect
	// +optional
	Mode WAFMode `json:"mode,omitempty"`

	// paranoiaLevel is CRS's paranoia level, 1 to 4: higher levels run
	// more rules and match more false positives. The forge exclusions are
	// tested at 1 and 2. Defaults to 1.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4
	// +kubebuilder:default:=1
	// +optional
	ParanoiaLevel int32 `json:"paranoiaLevel,omitempty"`

	// inboundAnomalyThreshold is the anomaly score at which CRS blocks a
	// request: a critical match scores 5, an error 4, a warning 3, a
	// notice 2. Defaults to 5, CRS's default, so one critical match blocks.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	// +kubebuilder:default:=5
	// +optional
	InboundAnomalyThreshold int32 `json:"inboundAnomalyThreshold,omitempty"`

	// rulesFrom adds SecLang rules from ConfigMap keys in the forge's
	// namespace, before or after CRS, in list order within each stage.
	// Editing them reaches the WAF within about a minute, without a
	// restart. A missing ConfigMap or key, or a rule set that doesn't
	// compile, leaves the rules the WAF runs as they were and sets WAFReady
	// to False.
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	RulesFrom []WAFRulesSource `json:"rulesFrom,omitempty"`

	// trustedProxies are the addresses or CIDRs, such as the ingress
	// controller's pods, whose X-Forwarded-For the WAF believes for the
	// client's address in its rules and audit log, and whose X-Real-IP it
	// passes on to the forge and Anubis; from any other peer it replaces
	// X-Real-IP with the peer. Defaults to none in Sidecar placement, so
	// the client is the connection's peer. Deployment placement trusts
	// podCIDR as well.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=64
	// +kubebuilder:validation:items:XValidation:rule="isIP(self) || isCIDR(self)",message="must be an IP address or a CIDR"
	// +listType=atomic
	// +optional
	TrustedProxies []string `json:"trustedProxies,omitempty"`

	// image is the forge-waf image. Defaults to the release matching this
	// operator.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Image string `json:"image,omitempty"`

	// resources for the WAF container. Request bodies up to 128 KiB are
	// buffered in memory and larger ones, up to 13 MiB, in /tmp.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// replicas is the number of WAF pods in Deployment placement, spread
	// across nodes, with a PodDisruptionBudget allowing one down at a time.
	// Defaults to 2.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// podCIDR is the cluster's pod CIDR, such as 10.244.0.0/16, which the
	// forge trusts for X-Forwarded-For in Deployment placement so that it
	// sees the client's address rather than the WAF's. Required with
	// Deployment placement: the operator can't discover it portably. A pod
	// that reaches the forge directly can then set the address the forge
	// logs for it, though not get past anything with it.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="must be a CIDR"
	// +optional
	PodCIDR string `json:"podCIDR,omitempty"`
}

// WAFRulesSource is a ConfigMap key holding SecLang rules, and where in
// the rule set they load.
type WAFRulesSource struct {
	// name of the ConfigMap.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`

	// key holding the rules.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Key string `json:"key"`

	// stage is BeforeCRS, for exclusions, or AfterCRS, for rules of your
	// own.
	// +required
	Stage WAFRulesStage `json:"stage"`
}

// WAFStatus reports a forge's WAF.
type WAFStatus struct {
	// placement is where the WAF serves the forge's traffic now. While
	// spec.waf.placement changes, it stays the old placement until the new
	// one is available.
	// +optional
	Placement WAFPlacement `json:"placement,omitempty"`

	// mode is the mode of the rule set the operator last wrote.
	// +optional
	Mode WAFMode `json:"mode,omitempty"`

	// crsVersion is the Core Rule Set release the operator validated the
	// rules with.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	CRSVersion string `json:"crsVersion,omitempty"`

	// rulesHash identifies the rule set the operator last wrote to the
	// <name>-waf-rules ConfigMap.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	RulesHash string `json:"rulesHash,omitempty"`

	// loadedRulesHash identifies the rule set the WAF reports it runs.
	// While it differs from rulesHash, a change hasn't reached the WAF yet.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	LoadedRulesHash string `json:"loadedRulesHash,omitempty"`
}
