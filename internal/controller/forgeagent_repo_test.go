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
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

var _ = Describe("Repo spec.agents", func() {
	ctx := context.Background()
	const (
		collaborators = "/api/v1/repos/acme/widgets/collaborators"
		agentBot      = "fa-repo-bot"
	)

	Context("collaborators", func() {
		sync := func(f *fakeGitea, spec []hyperspikeiov1.RepoCollaborator, bots []string, m *hyperspikeiov1.RepoManagedStatus) []fakeRequest {
			GinkgoHelper()
			s := settingsFor(f, hyperspikeiov1.RepoSpec{Collaborators: spec})
			s.agentBots = bots
			Expect(s.syncCollaborators(m)).To(Succeed())
			return f.writes()
		}

		It("gives an agent's bot read access beside no collaborators, and records it", func() {
			f := newFakeGitea(map[string]fakeResponse{
				"GET " + collaborators:                  {http.StatusOK, []map[string]any{}},
				"PUT " + collaborators + "/" + agentBot: {http.StatusNoContent, nil},
			})
			defer f.Close()
			m := &hyperspikeiov1.RepoManagedStatus{}
			writes := sync(f, nil, []string{agentBot}, m)
			Expect(writes).To(HaveLen(1))
			Expect(writes[0].route).To(Equal("PUT " + collaborators + "/" + agentBot))
			Expect(writes[0].body).To(HaveKeyWithValue("permission", "read"))
			Expect(m.Collaborators).To(ConsistOf(agentBot))
		})

		It("adds the bot beside the spec's collaborators, and keeps the spec's permission for a bot it lists", func() {
			f := newFakeGitea(map[string]fakeResponse{
				"GET " + collaborators:                  {http.StatusOK, []map[string]any{}},
				"PUT " + collaborators + "/" + testBob:  {http.StatusNoContent, nil},
				"PUT " + collaborators + "/" + agentBot: {http.StatusNoContent, nil},
			})
			defer f.Close()
			m := &hyperspikeiov1.RepoManagedStatus{}
			writes := sync(f, []hyperspikeiov1.RepoCollaborator{{User: testBob}, {User: agentBot, Permission: "write"}},
				[]string{agentBot}, m)
			Expect(writes).To(HaveLen(2))
			Expect(writes[1].body).To(HaveKeyWithValue("permission", "write"))
			Expect(m.Collaborators).To(ConsistOf(testBob, agentBot))
		})

		It("removes the bot once no agent serves the repository", func() {
			f := newFakeGitea(map[string]fakeResponse{
				"GET " + collaborators:                     {http.StatusOK, []map[string]any{{faLogin: agentBot}, {faLogin: testBob}}},
				"DELETE " + collaborators + "/" + agentBot: {http.StatusNoContent, nil},
			})
			defer f.Close()
			m := &hyperspikeiov1.RepoManagedStatus{Collaborators: []string{agentBot}}
			writes := sync(f, nil, nil, m)
			Expect(writes).To(HaveLen(1))
			Expect(writes[0].route).To(Equal("DELETE " + collaborators + "/" + agentBot))
			Expect(m.Collaborators).To(BeEmpty())
		})
	})

	Context("admission", func() {
		const ns = "fa-admission"
		var r *RepoReconciler
		instance := types.NamespacedName{Namespace: ns, Name: faForge}

		BeforeEach(func() {
			r = &RepoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Or(Succeed(), MatchError(ContainSubstring("already exists"))))
			for _, obj := range []*hyperspikeiov1.User{
				{ObjectMeta: metav1.ObjectMeta{Name: agentBot, Namespace: ns},
					Spec: hyperspikeiov1.UserSpec{Bot: true, Email: "b@example.com", Instance: hyperspikeiov1.InstanceType{Name: faForge}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "fa-far-bot", Namespace: ns},
					Spec: hyperspikeiov1.UserSpec{Bot: true, Email: "f@example.com", Instance: hyperspikeiov1.InstanceType{Name: faOther}}},
			} {
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				DeferCleanup(cleanup, ctx, obj.DeepCopy())
			}
			for name, user := range map[string]string{"fa-near": agentBot, "fa-far": "fa-far-bot"} {
				agent := &hyperspikeiov1.ForgeAgent{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
					Spec: hyperspikeiov1.ForgeAgentSpec{OrgRef: hyperspikeiov1.LocalRef{Name: "o"}, UserRef: hyperspikeiov1.LocalRef{Name: user},
						Token: "t", RunnerRef: hyperspikeiov1.LocalRef{Name: "r"}, Command: []string{faAgent},
						Triggers: []hyperspikeiov1.ForgeAgentTrigger{{IssueLabel: faAgent}}}}
				Expect(k8sClient.Create(ctx, agent)).To(Succeed())
				DeferCleanup(cleanup, ctx, agent.DeepCopy())
			}
		})

		admit := func(namespace string, agents ...hyperspikeiov1.ForgeAgentRef) (*hyperspikeiov1.Repo, []string) {
			GinkgoHelper()
			repo := &hyperspikeiov1.Repo{ObjectMeta: metav1.ObjectMeta{Name: "fa-r", Namespace: namespace},
				Spec: hyperspikeiov1.RepoSpec{Agents: agents}}
			bots, err := r.admitAgents(ctx, repo, instance)
			Expect(err).NotTo(HaveOccurred())
			return repo, bots
		}

		It("admits an agent on the same forge in its namespace, and reports the others", func() {
			repo, bots := admit(ns, hyperspikeiov1.ForgeAgentRef{Name: "fa-near"})
			Expect(bots).To(ConsistOf(agentBot))
			cond := meta.FindStatusCondition(repo.Status.Conditions, conditionAgentsAdmitted)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))

			repo, bots = admit(ns, hyperspikeiov1.ForgeAgentRef{Name: "fa-near"}, hyperspikeiov1.ForgeAgentRef{Name: "fa-far"},
				hyperspikeiov1.ForgeAgentRef{Name: "fa-missing"})
			Expect(bots).To(ConsistOf(agentBot), "an admitted agent keeps its access beside refused ones")
			cond = meta.FindStatusCondition(repo.Status.Conditions, conditionAgentsAdmitted)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Message).To(ContainSubstring("another forge"))
			Expect(cond.Message).To(ContainSubstring("doesn't exist"))

			repo, bots = admit(DEFAULT, hyperspikeiov1.ForgeAgentRef{Name: "fa-near", Namespace: ns})
			Expect(bots).To(BeEmpty())
			cond = meta.FindStatusCondition(repo.Status.Conditions, conditionAgentsAdmitted)
			Expect(cond.Reason).To(Equal(reasonAgentNotAllowed), "an agent admits its own namespace by default")

			repo, _ = admit(ns)
			Expect(meta.FindStatusCondition(repo.Status.Conditions, conditionAgentsAdmitted)).To(BeNil())
		})
	})
})
