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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HaganeRunnerClass is the class of a Hagane runner.
// +kubebuilder:validation:Enum=Standard;Agent
type HaganeRunnerClass string

const (
	// HaganeRunnerStandard runners take people's runs.
	HaganeRunnerStandard HaganeRunnerClass = "Standard"
	// HaganeRunnerAgent runners take only bots' and agents' runs, under
	// Hagane's trusted-workflow policy.
	HaganeRunnerAgent HaganeRunnerClass = "Agent"
)

// HaganeRunnerScaleSetSpec is the desired state of a HaganeRunnerScaleSet.
// +kubebuilder:validation:XValidation:rule="!has(self.agent) || (has(self.dockerInDocker) && !self.dockerInDocker)",message="agent needs dockerInDocker: false; a sandboxed job can't run a privileged Docker daemon"
// +kubebuilder:validation:XValidation:rule="has(self.credentialsSecretRef) != has(self.spiffe)",message="exactly one of credentialsSecretRef and spiffe"
// +kubebuilder:validation:XValidation:rule="!has(self.spiffe) || has(self.haganeRef) || has(self.spiffe.id)",message="spiffe needs haganeRef, or spiffe.id for a Hagane this operator doesn't run"
type HaganeRunnerScaleSetSpec struct {
	// url of the Hagane instance, as both the operator and the runner pods
	// reach it, such as https://hagane.example.com.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://`
	// +required
	URL string `json:"url"`

	// credentialsSecretRef is the key of a Secret, in the scale set's
	// namespace, holding a Hagane token that may manage the org's (or the
	// repository's) runners: a bot's token with the scope org:runners (or
	// repo:runners). The operator rotates it: at once when it finds a token
	// it didn't make, then daily, each new token living 30 days, and writes
	// the new one back to this key. Hagane revokes the old one. A CronJob
	// the operator makes beside the scale set rotates it too, so it doesn't
	// run out while the operator is stopped. Nobody needs to rotate it, but
	// the Secret must be one the operator may update, not one a GitOps tool
	// or an external secret store keeps resetting. The runner pods never
	// see it.
	// Exactly one of credentialsSecretRef and spiffe.
	// +optional
	CredentialsSecretRef *corev1.SecretKeySelector `json:"credentialsSecretRef,omitempty"`

	// spiffe authenticates the scale set to Hagane with a JWT-SVID, from
	// the operator's own Workload API, in place of a token: there is then
	// no Secret, no rotation and no CronJob. With haganeRef, the operator
	// makes the scale set's bot (scaler-<namespace>-<name>, an owner of the
	// org whose SVIDs hold only org:runners, or repo:runners), and in
	// spireControllerManager mode registers its ID for the operator's pod.
	// Without one, the bot, its binding and the registration are yours.
	// +optional
	Spiffe *HaganeScaleSetSpiffe `json:"spiffe,omitempty"`

	// haganeRef names a Hagane in the scale set's namespace that this
	// operator runs: spiffe then takes its trust domain, mode and
	// audience from it.
	// +optional
	HaganeRef *corev1.LocalObjectReference `json:"haganeRef,omitempty"`

	// caSecretRef is the key of a Secret, in the scale set's namespace,
	// holding the PEM CA certificates that signed Hagane's certificate,
	// when they aren't publicly trusted. The operator and the runner pods
	// trust them on top of the public CAs.
	// +optional
	CASecretRef *corev1.SecretKeySelector `json:"caSecretRef,omitempty"`

	// org is the Hagane org whose jobs the runners take: those of every
	// repository in it, or of repository alone when that is set.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +required
	Org string `json:"org"`

	// repository limits the runners to one repository of the org; they
	// are registered as the repository's own.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +optional
	Repository string `json:"repository,omitempty"`

	// scaleSetName is the name the scale set is registered with in Hagane,
	// unique in its org (or repository). Hagane splits the demand across
	// every scale set registered there, whichever operator or cluster runs
	// it. Defaults to namespace/name; set it when another cluster
	// registers a scale set of the same namespace and name for the same
	// org (Registered is then False, NameTaken). Of two scale sets that fit
	// a job equally well, the one with the lowest name runs it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ScaleSetName string `json:"scaleSetName,omitempty"`

	// class of the runners: Standard runners take people's runs; Agent
	// runners take only bots' and agents' runs. Defaults to Standard.
	// +kubebuilder:default=Standard
	// +optional
	Class HaganeRunnerClass `json:"class,omitempty"`

	// labels the runners carry, as forgejo-runner takes them: a name, or
	// name:docker://image to run that label's jobs in a container of the
	// image, such as ubuntu-latest:docker://node:24-bookworm. A job runs
	// on these runners when every label of its runs-on is among them.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=1024
	// +listType=set
	// +required
	Labels []string `json:"labels"`

	// minRunners keeps this many runners started and waiting for a job,
	// so a job doesn't wait for a pod to start. Defaults to 0.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	MinRunners *int32 `json:"minRunners,omitempty"`

	// maxRunners caps the runner pods the scale set has at once, busy or
	// not. Defaults to 10.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +optional
	MaxRunners *int32 `json:"maxRunners,omitempty"`

	// pollIntervalSeconds is how often the operator reads Hagane's demand
	// for the scale set's labels. Defaults to 15.
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=600
	// +optional
	PollIntervalSeconds *int32 `json:"pollIntervalSeconds,omitempty"`

	// idleTimeoutMinutes is how long a runner pod may wait without a job
	// before the operator removes it, when the demand no longer needs it,
	// and how long it may take to start before the operator replaces it.
	// Defaults to 5.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1440
	// +optional
	IdleTimeoutMinutes *int32 `json:"idleTimeoutMinutes,omitempty"`

	// dockerInDocker runs a privileged Docker daemon beside each runner, as
	// a native sidecar, for the jobs' containers. Without it, the pod
	// template must give the runner a Docker host, or its labels must run
	// jobs on the runner's own host (name:host). Defaults to true.
	// +optional
	DockerInDocker *bool `json:"dockerInDocker,omitempty"`

	// template is the runner pods' template: node selectors, tolerations,
	// resources and the like. A container named runner is the runner (the
	// operator sets its command, and its image when it has none); the
	// operator adds its own volumes, environment and the Docker daemon.
	// +optional
	Template *corev1.PodTemplateSpec `json:"template,omitempty"`

	// agent runs each runner pod, and so its one job, in a sandbox for AI
	// agents: a RuntimeClass, a deadline, no Kubernetes credentials, and
	// egress only to the Hagane, cluster DNS, the model gateway and what
	// it lists. The egress policy is written before any pod starts; a
	// sandbox the cluster can't give (a RuntimeClass that doesn't exist, a
	// host name without Cilium) starts no pods, and Ready says why. Give
	// the scale set class Agent for Hagane's agent tasks. Needs
	// dockerInDocker: false.
	// +optional
	Agent *RunnerAgent `json:"agent,omitempty"`
}

// HaganeScaleSetSpiffe is how a scale set gets its SVID.
type HaganeScaleSetSpiffe struct {
	// id is the scale set's SPIFFE ID. Defaults, with haganeRef, to
	// spiffe://<trust domain>/forge-operator/scaleset/<namespace>/<name>.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^spiffe://[a-z0-9._-]+/.+`
	// +optional
	ID string `json:"id,omitempty"`

	// audience the SVID is for: Hagane's HAGANE_SPIFFE_AUDIENCE.
	// Defaults to the haganeRef's, or else url's scheme and host.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:MinLength=1
	// +optional
	Audience string `json:"audience,omitempty"`
}

// HaganeRunnerScaleSetStatus is the observed state of a HaganeRunnerScaleSet.
type HaganeRunnerScaleSetStatus struct {
	// observedGeneration is the generation the status was computed for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// queuedJobs is the number of jobs Hagane has queued that these runners
	// could take now, as of the last poll.
	// +optional
	QueuedJobs int64 `json:"queuedJobs,omitempty"`

	// heldJobs is the number of queued jobs these runners could take but
	// that wait on their concurrency group or a deployment's approval.
	// +optional
	HeldJobs int64 `json:"heldJobs,omitempty"`

	// runningJobs is the number of jobs running that these runners could
	// take, on any runner.
	// +optional
	RunningJobs int64 `json:"runningJobs,omitempty"`

	// cededJobs is the number of queued jobs these runners could take that
	// another scale set registered with Hagane fits more specifically, so
	// that scale set runs them; all of them while this one's lease has run
	// out.
	// +optional
	CededJobs int64 `json:"cededJobs,omitempty"`

	// scaleSetID is the scale set's id in Hagane, once registered.
	// +optional
	ScaleSetID int64 `json:"scaleSetID,omitempty"`

	// scaleSetName is the name it is registered with.
	// +optional
	ScaleSetName string `json:"scaleSetName,omitempty"`

	// leaseExpiresAt is when the registration's lease runs out unless the
	// operator renews it, which it does at every poll. Once it has run
	// out, Hagane counts the scale set's jobs for the others.
	// +optional
	LeaseExpiresAt *metav1.Time `json:"leaseExpiresAt,omitempty"`

	// credentialExpiresAt is when the token in credentialsSecretRef
	// expires. The operator rotates it well before then.
	// +optional
	CredentialExpiresAt *metav1.Time `json:"credentialExpiresAt,omitempty"`

	// credentialRotatedAt is when the operator last rotated the token.
	// +optional
	CredentialRotatedAt *metav1.Time `json:"credentialRotatedAt,omitempty"`

	// credential is what the scale set authenticates to Hagane with:
	// Token, or SPIFFE.
	// +optional
	Credential HaganeCredential `json:"credential,omitempty"`

	// spiffeID is the SPIFFE ID it authenticates as, with spiffe.
	// +optional
	SpiffeID string `json:"spiffeID,omitempty"`

	// scalerBot is the bot the operator made for it, with spiffe and
	// haganeRef.
	// +optional
	ScalerBot string `json:"scalerBot,omitempty"`

	// scalerBotHagane is the Hagane, in the scale set's namespace, that
	// holds scalerBot: haganeRef may be gone by the time it is removed.
	// +optional
	ScalerBotHagane string `json:"scalerBotHagane,omitempty"`

	// activeRunners is the number of the scale set's runner pods running a
	// job.
	// +optional
	ActiveRunners int32 `json:"activeRunners,omitempty"`

	// idleRunners is the number of the scale set's runner pods starting or
	// waiting for a job.
	// +optional
	IdleRunners int32 `json:"idleRunners,omitempty"`

	// conditions report the scale set's state. "Ready" is True while the
	// operator follows Hagane's demand, and False, with a reason, when it
	// can't read its credentials or Hagane refuses it, or when runner pods
	// didn't start within idleTimeoutMinutes (RunnerPodsNotStarting).
	// "Registered" is True while the scale set is registered with Hagane
	// and its lease renewed, and False (NameTaken, RegistrationFailed)
	// when it isn't; a scale set that isn't registered starts no runners.
	// "CredentialRotated" is True while the token is rotated on time, and
	// False (RotationFailing, Superseded or NotRotatable) when it can't be,
	// days before it expires.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=hrss

// HaganeRunnerScaleSet runs one-job Actions runner pods for a Hagane org
// or repository, as many as Hagane has jobs queued for its labels, each
// made just in time with its own credential.
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type="string",priority=1,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Registered",type="string",priority=1,JSONPath=`.status.conditions[?(@.type=="Registered")].status`
// +kubebuilder:printcolumn:name="Org",type="string",JSONPath=".spec.org"
// +kubebuilder:printcolumn:name="Queued",type="integer",JSONPath=".status.queuedJobs"
// +kubebuilder:printcolumn:name="Active",type="integer",JSONPath=".status.activeRunners"
// +kubebuilder:printcolumn:name="Idle",type="integer",JSONPath=".status.idleRunners"
// +kubebuilder:printcolumn:name="Token Expires",type="date",priority=1,JSONPath=".status.credentialExpiresAt"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type HaganeRunnerScaleSet struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the desired state of the HaganeRunnerScaleSet.
	// +required
	Spec HaganeRunnerScaleSetSpec `json:"spec"`
	// status is the observed state of the HaganeRunnerScaleSet.
	// +optional
	Status HaganeRunnerScaleSetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// HaganeRunnerScaleSetList is a list of HaganeRunnerScaleSets.
type HaganeRunnerScaleSetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of HaganeRunnerScaleSets.
	// +required
	Items []HaganeRunnerScaleSet `json:"items"`
}
