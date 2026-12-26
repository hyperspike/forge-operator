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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// LocalRef names an object in the referring object's namespace.
type LocalRef struct {
	// name of the object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
}

// ForgeAgentSpec is a standing AI agent: the bot it acts as, the Org and
// Runner it runs in, the command it runs, and the issue labels that start
// it.
// +kubebuilder:validation:XValidation:rule="(has(self.homeRepo) ? self.homeRepo : 'agent') == (has(oldSelf.homeRepo) ? oldSelf.homeRepo : 'agent')",message="homeRepo can't be changed"
type ForgeAgentSpec struct {
	// orgRef is the agent's Org, in the ForgeAgent's namespace. It holds
	// the home repository, where the agent's jobs run, and a fork of each
	// repository the agent works on. Give each agent an Org of its own:
	// two agents sharing one share each fork, and every Actions secret of
	// the Org reaches the agent's jobs.
	// +required
	OrgRef LocalRef `json:"orgRef"`

	// userRef is the bot the agent acts as: a User with bot: true, in the
	// ForgeAgent's namespace. The operator gives it read access to each
	// repository that opts in, and write access to its fork.
	// +required
	UserRef LocalRef `json:"userRef"`

	// token names one of the User's tokens (spec.tokens[].name). The
	// agent's jobs read issues, push and open pull requests with it, so it
	// needs write:repository and read:issue, and it must not be limited to
	// repositories, since the forks are created after it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +required
	Token string `json:"token"`

	// runnerRef is the Runner the agent's jobs run on, in the ForgeAgent's
	// namespace: one with spec.agent, registered to orgRef's Org.
	// +required
	RunnerRef LocalRef `json:"runnerRef"`

	// label is the runner label the agent's job runs on: letters, digits,
	// '.', '_' and '-'. Defaults to the name of the Runner's first label.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	// +optional
	Label string `json:"label,omitempty"`

	// command is the agent CLI and its arguments, from the runner's image,
	// such as ["claude", "-p", "--dangerously-skip-permissions"]. It runs in
	// a clone of the repository, with prompt as its last argument.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=4096
	// +required
	Command []string `json:"command"`

	// prompt is the task given to command. The issue isn't part of it: the
	// agent gets the issue's title and body in a file named by
	// AGENT_ISSUE_FILE, so the issue's text is never part of a command
	// line. Defaults to asking the agent to resolve the issue in that file,
	// run the tests and commit its work.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=8192
	// +optional
	Prompt string `json:"prompt,omitempty"`

	// triggers start the agent. An open issue that carries a trigger's
	// label, in a repository that opted in, is worked on once.
	// +listType=map
	// +listMapKey=issueLabel
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +required
	Triggers []ForgeAgentTrigger `json:"triggers"`

	// allowedRepos says which namespaces' Repos may opt in to the agent.
	// Defaults to the ForgeAgent's own namespace.
	// +optional
	AllowedRepos *AllowedRepos `json:"allowedRepos,omitempty"`

	// homeRepo is the name of the home repository, in orgRef's Org.
	// Defaults to agent. It can't be changed.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]+$`
	// +optional
	HomeRepo string `json:"homeRepo,omitempty"`
}

// ForgeAgentTrigger is something that starts the agent on an issue.
type ForgeAgentTrigger struct {
	// issueLabel is a label that starts the agent on an open issue. Only
	// people with write access to a repository can label its issues.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +required
	IssueLabel string `json:"issueLabel"`
}

// AllowedReposFrom is where Repos may opt in to a ForgeAgent from.
// +kubebuilder:validation:Enum=Same;All;Selector
type AllowedReposFrom string

const (
	// AllowedReposSame admits Repos in the ForgeAgent's namespace.
	AllowedReposSame AllowedReposFrom = "Same"
	// AllowedReposAll admits Repos in every namespace.
	AllowedReposAll AllowedReposFrom = "All"
	// AllowedReposSelector admits Repos in the namespaces namespaceSelector
	// selects.
	AllowedReposSelector AllowedReposFrom = "Selector"
)

// AllowedRepos says which namespaces' Repos may opt in to a ForgeAgent.
// +kubebuilder:validation:XValidation:rule="(has(self.from) && self.from == 'Selector') == has(self.namespaceSelector)",message="namespaceSelector is set exactly when from is Selector"
type AllowedRepos struct {
	// from is Same (the ForgeAgent's namespace), All or Selector. Defaults
	// to Same.
	// +kubebuilder:default:=Same
	// +optional
	From AllowedReposFrom `json:"from,omitempty"`

	// namespaceSelector selects the namespaces whose Repos may opt in,
	// when from is Selector.
	// +optional
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`
}

// ForgeAgentRepoStatus is a Repo that lists the agent in spec.agents.
type ForgeAgentRepoStatus struct {
	// namespace of the Repo.
	// +kubebuilder:validation:MaxLength=63
	// +required
	Namespace string `json:"namespace"`

	// name of the Repo.
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`

	// repository is the forge's owner/name of the repository.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Repository string `json:"repository,omitempty"`

	// fork is the agent's fork of the repository, as owner/name.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Fork string `json:"fork,omitempty"`

	// webhookID is the repository webhook that tells the operator when an
	// issue is labelled, when the operator's webhook server is on.
	// +optional
	WebhookID int64 `json:"webhookID,omitempty"`

	// reason is Admitted, or why the agent doesn't serve the Repo:
	// AgentNotAllowed, AgentOnOtherForge, RepoNotReady, ForkNameTaken, or
	// ForkHasOpenPRs for a Repo that no longer opts in whose fork is kept
	// for its open pull requests.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Reason string `json:"reason,omitempty"`

	// message says more about reason.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
}

// ForgeAgentStatus is the observed state of a ForgeAgent.
type ForgeAgentStatus struct {
	// observedGeneration is the metadata.generation the controller last
	// reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// homeRepo is the home repository, as owner/name.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	HomeRepo string `json:"homeRepo,omitempty"`

	// workflowSHA is the blob of the workflow the operator last wrote to
	// the home repository. A file that differs from the operator's is set
	// back.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	WorkflowSHA string `json:"workflowSHA,omitempty"`

	// repos are the Repos that list the agent, admitted or not, and the
	// ones whose forks are kept for open pull requests.
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=256
	// +optional
	Repos []ForgeAgentRepoStatus `json:"repos,omitempty"`

	// dispatched is the number of tasks the operator started: issues it
	// claimed and started the workflow for.
	// +optional
	Dispatched int64 `json:"dispatched,omitempty"`

	// lastDispatchTime is when the operator last started a task.
	// +optional
	LastDispatchTime *metav1.Time `json:"lastDispatchTime,omitempty"`

	// conditions report the agent's state. "Ready" is True, with reason
	// Synced, once the home repository, its workflow and the forks are in
	// place and no runner outside the agent's sandbox can take its jobs;
	// otherwise False, with the reason, and no tasks are started.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ForgeAgent is a standing AI agent. Issues labelled with one of its
// triggers, in repositories that opt in through Repo.spec.agents, are
// worked on by its command in a job on its agent Runner, which pushes to
// the agent's fork and opens a pull request as its bot.
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Home",type="string",priority=1,JSONPath=".status.homeRepo"
// +kubebuilder:printcolumn:name="Dispatched",type="integer",priority=1,JSONPath=".status.dispatched"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type ForgeAgent struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec is the desired state of the ForgeAgent.
	// +required
	Spec ForgeAgentSpec `json:"spec"`

	// status is the observed state of the ForgeAgent.
	// +optional
	Status ForgeAgentStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// ForgeAgentList is a list of ForgeAgents.
type ForgeAgentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of ForgeAgents.
	// +required
	Items []ForgeAgent `json:"items"`
}

// HomeRepoName is the home repository's name in the agent's Org.
func (a *ForgeAgent) HomeRepoName() string {
	if a.Spec.HomeRepo != "" {
		return a.Spec.HomeRepo
	}
	return "agent"
}
