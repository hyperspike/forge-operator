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

package controller

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Reasons a ForgeAgent doesn't serve a Repo that lists it, shared by the
// Repo's AgentsAdmitted condition and the ForgeAgent's status.repos.
const (
	reasonAgentAdmitted    = "Admitted"
	reasonAgentNotFound    = "AgentNotFound"
	reasonAgentNotAllowed  = "AgentNotAllowed"
	reasonAgentOtherForge  = "AgentOnOtherForge"
	reasonAgentRepoPending = "RepoNotReady"
)

// conditionAgentsAdmitted is the Repo condition that reports whether every
// agent in spec.agents admits it.
const conditionAgentsAdmitted = "AgentsAdmitted"

// repoAgentKeys are the ForgeAgents repo lists.
func repoAgentKeys(repo *hyperv1.Repo) []types.NamespacedName {
	keys := make([]types.NamespacedName, 0, len(repo.Spec.Agents))
	for _, a := range repo.Spec.Agents {
		keys = append(keys, types.NamespacedName{Namespace: refNamespace(a.Namespace, repo.Namespace), Name: a.Name})
	}
	return keys
}

// reposListing lists the Repos, in any namespace, that list the ForgeAgent
// at key. A Repo names an agent in another namespace, so there is no
// narrower list; the cache serves it.
func reposListing(ctx context.Context, c client.Reader, key types.NamespacedName) ([]*hyperv1.Repo, error) {
	list := &hyperv1.RepoList{}
	if err := c.List(ctx, list); err != nil {
		return nil, err
	}
	var out []*hyperv1.Repo
	for i := range list.Items {
		if slices.Contains(repoAgentKeys(&list.Items[i]), key) {
			out = append(out, &list.Items[i])
		}
	}
	return out, nil
}

// agentAdmits reports whether agent's allowedRepos admits a Repo in the
// namespace ns.
func agentAdmits(ctx context.Context, c client.Reader, agent *hyperv1.ForgeAgent, ns string) (bool, error) {
	from, sel := string(hyperv1.AllowedReposSame), (*metav1.LabelSelector)(nil)
	if allowed := agent.Spec.AllowedRepos; allowed != nil {
		from, sel = string(allowed.From), allowed.NamespaceSelector
	}
	return namespaceAdmitted(ctx, c, from, sel, agent.Namespace, ns)
}

// namespaceAdmitted reports whether an allow list of the form of
// allowedRepos and allowedAgents, on an object in the namespace own, admits
// the namespace ns: from is Same (or empty), All or Selector, which reads
// ns's labels.
func namespaceAdmitted(ctx context.Context, c client.Reader, from string, selector *metav1.LabelSelector, own, ns string) (bool, error) {
	switch from {
	case "All":
		return true, nil
	case "Selector":
		if selector == nil {
			return false, nil
		}
		sel, err := metav1.LabelSelectorAsSelector(selector)
		if err != nil {
			return false, err
		}
		namespace := &corev1.Namespace{}
		if err := c.Get(ctx, types.NamespacedName{Name: ns}, namespace); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return sel.Matches(k8slabels.Set(namespace.Labels)), nil
	default:
		return ns == own, nil
	}
}

// agentAdmission is whether one ForgeAgent serves one Repo.
type agentAdmission struct {
	key    types.NamespacedName
	agent  *hyperv1.ForgeAgent
	reason string
	msg    string
	// bot is the agent's bot account, once it is admitted and its User
	// exists.
	bot string
}

func (a agentAdmission) admitted() bool { return a.reason == reasonAgentAdmitted }

// admitAgent decides whether the ForgeAgent at key serves repo: it exists,
// isn't being deleted, admits repo's namespace, and its bot is on the forge
// repoInstance names.
func admitAgent(ctx context.Context, c client.Reader, repo *hyperv1.Repo, key types.NamespacedName,
	repoInstance types.NamespacedName) (agentAdmission, error) {
	out := agentAdmission{key: key}
	agent := &hyperv1.ForgeAgent{}
	if err := c.Get(ctx, key, agent); err != nil {
		if apierrors.IsNotFound(err) {
			out.reason, out.msg = reasonAgentNotFound, fmt.Sprintf("ForgeAgent %s doesn't exist", key)
			return out, nil
		}
		return out, err
	}
	out.agent = agent
	if !agent.DeletionTimestamp.IsZero() {
		out.reason, out.msg = reasonAgentNotFound, fmt.Sprintf("ForgeAgent %s is being deleted", key)
		return out, nil
	}
	ok, err := agentAdmits(ctx, c, agent, repo.Namespace)
	if err != nil {
		return out, err
	}
	if !ok {
		out.reason = reasonAgentNotAllowed
		out.msg = fmt.Sprintf("ForgeAgent %s doesn't admit Repos from namespace %s in its allowedRepos", key, repo.Namespace)
		return out, nil
	}
	user := &hyperv1.User{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: agent.Spec.UserRef.Name}, user); err != nil {
		if apierrors.IsNotFound(err) {
			out.reason, out.msg = reasonAgentRepoPending, fmt.Sprintf("ForgeAgent %s's User %s doesn't exist yet", key, agent.Spec.UserRef.Name)
			return out, nil
		}
		return out, err
	}
	if !user.Spec.Bot {
		out.reason, out.msg = reasonAgentRepoPending, fmt.Sprintf("ForgeAgent %s's User %s isn't a bot", key, user.Name)
		return out, nil
	}
	if instanceKey(user.Spec.Instance, user.Namespace) != repoInstance {
		out.reason = reasonAgentOtherForge
		out.msg = fmt.Sprintf("ForgeAgent %s's bot is on another forge than the repository", key)
		return out, nil
	}
	out.reason, out.bot = reasonAgentAdmitted, user.Name
	return out, nil
}
