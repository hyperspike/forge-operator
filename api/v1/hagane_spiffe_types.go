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

// HaganeSpiffeSpec has the Hagane trust a SPIFFE trust domain, so the
// operator, scale sets, bot Users and agents' sandboxes authenticate with
// JWT-SVIDs in place of token Secrets (docs/design/hagane-spiffe.md). The
// operator doesn't install SPIRE.
// +kubebuilder:validation:XValidation:rule="has(self.spireControllerManager) != has(self.external)",message="set exactly one of spireControllerManager and external"
type HaganeSpiffeSpec struct {
	// trustDomain is the SPIFFE trust domain, as in spiffe://<trustDomain>/...
	// +kubebuilder:validation:Pattern=`^[a-z0-9._-]{1,255}$`
	// +required
	TrustDomain string `json:"trustDomain"`

	// spireControllerManager says SPIRE runs in this cluster with
	// spire-controller-manager, and the operator writes the
	// ClusterSPIFFEIDs of the workloads it runs.
	// +optional
	SpireControllerManager *HaganeSpireControllerManager `json:"spireControllerManager,omitempty"`

	// external says the issuer is another SPIFFE issuer, whose registrations are someone
	// else's. The operator writes none; it expects the IDs it names.
	// +optional
	External *HaganeSpiffeExternal `json:"external,omitempty"`

	// bundle is where Hagane gets the trust domain's JWT keys.
	// +required
	Bundle HaganeSpiffeBundle `json:"bundle"`

	// operatorID is the SPIFFE ID the operator authenticates to this
	// Hagane as. Defaults to
	// spiffe://<trustDomain>/forge-operator/hagane/<namespace>/<name>.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^spiffe://`
	// +optional
	OperatorID string `json:"operatorID,omitempty"`

	// workloadAPI is how pods the operator makes, such as agents'
	// sandboxes, reach the SPIFFE Workload API.
	// +optional
	WorkloadAPI HaganeWorkloadAPI `json:"workloadAPI,omitempty"`
}

// HaganeSpireControllerManager is SPIRE's controller manager in the cluster.
type HaganeSpireControllerManager struct {
	// className is the class the controller manager serves, set as the
	// ClusterSPIFFEIDs' spec.className; empty for a classless one.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ClassName string `json:"className,omitempty"`
}

// HaganeSpiffeExternal is a SPIFFE issuer the operator doesn't register
// workloads with.
type HaganeSpiffeExternal struct{}

// HaganeSpiffeBundle is where Hagane gets a trust domain's JWT keys: an
// endpoint it fetches and refreshes itself, or a ConfigMap the operator
// mirrors into it.
// +kubebuilder:validation:XValidation:rule="has(self.endpoint) != has(self.configMapRef)",message="set exactly one of endpoint and configMapRef"
type HaganeSpiffeBundle struct {
	// endpoint serves the trust domain's JWT keys as a JWK set: SPIRE's
	// OIDC discovery provider's /keys, or a SPIFFE bundle endpoint of the
	// https_web profile (SPIRE's own bundle endpoint speaks https_spiffe,
	// which Hagane doesn't). Hagane refreshes it, and at once when an SVID
	// names a key it doesn't have. Its host may be private (it is put in
	// HAGANE_SPIFFE_PRIVATE_HOSTS); a private CA goes in spec.trustCA.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://`
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// configMapRef is a ConfigMap holding the keys as a JWK set, such as
	// the one SPIRE Server's k8s_configmap BundlePublisher writes with
	// format "jwks". The operator uploads each version to Hagane.
	// +optional
	ConfigMapRef *HaganeConfigMapKeyRef `json:"configMapRef,omitempty"`
}

// HaganeConfigMapKeyRef is a key of a ConfigMap, in any namespace.
type HaganeConfigMapKeyRef struct {
	// name of the ConfigMap.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
	// namespace defaults to the Hagane's.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// key holding the JWK set; may be left out when the ConfigMap has
	// only one.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Key string `json:"key,omitempty"`
}

// HaganeWorkloadAPI is how a pod reaches the SPIFFE Workload API.
// +kubebuilder:validation:XValidation:rule="!(has(self.csiDriver) && has(self.hostPath))",message="set at most one of csiDriver and hostPath"
type HaganeWorkloadAPI struct {
	// csiDriver mounts the Workload API with this CSI driver, read-only.
	// The default, when hostPath isn't set, is csi.spiffe.io.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	CSIDriver string `json:"csiDriver,omitempty"`
	// hostPath mounts this directory of the node, holding the agent's
	// socket, read-only.
	// +kubebuilder:validation:MaxLength=4096
	// +kubebuilder:validation:Pattern=`^/`
	// +optional
	HostPath string `json:"hostPath,omitempty"`
	// socketName is the agent's socket in the mount. Defaults to
	// spire-agent.sock.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SocketName string `json:"socketName,omitempty"`
}

// HaganeCredential is how the operator authenticates to a Hagane.
// +kubebuilder:validation:Enum=Token;SPIFFE
type HaganeCredential string

const (
	// HaganeCredentialToken is the operator-token Secret.
	HaganeCredentialToken HaganeCredential = "Token"
	// HaganeCredentialSPIFFE is the operator's JWT-SVID.
	HaganeCredentialSPIFFE HaganeCredential = "SPIFFE"
)

// HaganeSpiffeStatus is what the operator set up for spec.spiffe.
type HaganeSpiffeStatus struct {
	// trustDomain is the trust domain the enterprise trusts.
	// +optional
	TrustDomain string `json:"trustDomain,omitempty"`
	// audience is what an SVID for this Hagane must be addressed to: its
	// base URL.
	// +optional
	Audience string `json:"audience,omitempty"`
	// operatorID is the operator's SPIFFE ID, bound to its bot.
	// +optional
	OperatorID string `json:"operatorID,omitempty"`
	// credential is what the operator authenticates with now.
	// +optional
	Credential HaganeCredential `json:"credential,omitempty"`
	// bundleHash is the hash of the configMapRef bundle last uploaded.
	// +optional
	BundleHash string `json:"bundleHash,omitempty"`
}
