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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

var _ = Describe("ForgeAgent Controller", func() {
	ctx := context.Background()
	const (
		agentName   = "fa-coder"
		agentOrg    = "fa-agents"
		mainOrg     = "fa-acme"
		botName     = "fa-bot"
		runnerName  = "fa-runner"
		mainRepo    = "fa-widgets"
		tokenName   = faAgent
		adminSecret = "fa-forge-token"
		otherNS     = "fa-elsewhere"
	)
	key := types.NamespacedName{Name: agentName, Namespace: DEFAULT}
	homeKey := types.NamespacedName{Name: agentName + "-home", Namespace: DEFAULT}
	forkFull := agentOrg + "/" + mainOrg + "-" + mainRepo

	var (
		f *fakeAgentForge
		r *ForgeAgentReconciler
	)

	instance := func() hyperspikeiov1.InstanceType {
		return hyperspikeiov1.InstanceType{Connection: &hyperspikeiov1.GiteaConnection{
			URL: f.URL,
			TokenSecretRef: corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: adminSecret}, Key: runnerTokenKey},
		}}
	}
	create := func(obj client.Object) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(cleanup, ctx, obj.DeepCopyObject().(client.Object))
	}
	newOrg := func(name, ns string) {
		GinkgoHelper()
		o := &hyperspikeiov1.Org{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: hyperspikeiov1.OrgSpec{Instance: instance()}}
		create(o)
		o.Status.Provisioned = true
		Expect(k8sClient.Status().Update(ctx, o)).To(Succeed())
	}
	newRepo := func(ns, name string, agents ...hyperspikeiov1.ForgeAgentRef) *hyperspikeiov1.Repo {
		GinkgoHelper()
		repo := &hyperspikeiov1.Repo{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: hyperspikeiov1.RepoSpec{Org: &hyperspikeiov1.OrgRef{Name: mainOrg, Namespace: DEFAULT}, Agents: agents}}
		create(repo)
		repo.Status.Provisioned = true
		Expect(k8sClient.Status().Update(ctx, repo)).To(Succeed())
		f.addRepo(mainOrg + "/" + name)
		return repo
	}
	reconcileAgent := func() (*hyperspikeiov1.ForgeAgent, reconcile.Result, error) {
		GinkgoHelper()
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		agent := &hyperspikeiov1.ForgeAgent{}
		Expect(k8sClient.Get(ctx, key, agent)).To(Succeed())
		return agent, res, err
	}
	ready := func(agent *hyperspikeiov1.ForgeAgent) *metav1.Condition {
		return meta.FindStatusCondition(agent.Status.Conditions, conditionReady)
	}
	markHomeReady := func() {
		GinkgoHelper()
		home := &hyperspikeiov1.Repo{}
		Expect(k8sClient.Get(ctx, homeKey, home)).To(Succeed())
		home.Status.Provisioned = true
		meta.SetStatusCondition(&home.Status.Conditions, metav1.Condition{Type: conditionReady,
			Status: metav1.ConditionTrue, Reason: reasonSynced, ObservedGeneration: home.Generation})
		Expect(k8sClient.Status().Update(ctx, home)).To(Succeed())
		if f.repo(agentOrg+"/agent") == nil {
			f.addRepo(agentOrg + "/agent")
		}
	}
	// readyAgent reconciles the agent into Ready, past its home repository.
	readyAgent := func() *hyperspikeiov1.ForgeAgent {
		GinkgoHelper()
		_, _, err := reconcileAgent()
		Expect(err).NotTo(HaveOccurred())
		markHomeReady()
		agent, res, err := reconcileAgent()
		Expect(err).NotTo(HaveOccurred())
		Expect(ready(agent).Status).To(Equal(metav1.ConditionTrue), ready(agent).Message)
		Expect(res.RequeueAfter).To(Equal(forgeAgentPoll))
		return agent
	}

	newAgent := func(mutate func(*hyperspikeiov1.ForgeAgent)) {
		GinkgoHelper()
		agent := &hyperspikeiov1.ForgeAgent{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: hyperspikeiov1.ForgeAgentSpec{
				OrgRef:    hyperspikeiov1.LocalRef{Name: agentOrg},
				UserRef:   hyperspikeiov1.LocalRef{Name: botName},
				Token:     tokenName,
				RunnerRef: hyperspikeiov1.LocalRef{Name: runnerName},
				Command:   []string{"claude", "-p"},
				Triggers:  []hyperspikeiov1.ForgeAgentTrigger{{IssueLabel: faAgent}},
			},
		}
		if mutate != nil {
			mutate(agent)
		}
		Expect(k8sClient.Create(ctx, agent)).To(Succeed())
		DeferCleanup(func() {
			cleanup(ctx, &hyperspikeiov1.ForgeAgent{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
			// envtest has no garbage collector for the owned objects.
			cleanup(ctx, &hyperspikeiov1.Repo{ObjectMeta: metav1.ObjectMeta{Name: homeKey.Name, Namespace: DEFAULT}})
			cleanup(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: agentName + "-webhook", Namespace: DEFAULT}})
		})
	}

	// setup creates everything the agent names, ready, and one Repo that
	// opts in.
	setup := func(forgejo bool) {
		f = newFakeAgentForge(forgejo)
		DeferCleanup(f.Close)
		r = &ForgeAgentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(50)}
		create(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecret, Namespace: DEFAULT},
			Data: map[string][]byte{runnerTokenKey: []byte("admin-token")}})
		newOrg(agentOrg, DEFAULT)
		newOrg(mainOrg, DEFAULT)
		user := &hyperspikeiov1.User{ObjectMeta: metav1.ObjectMeta{Name: botName, Namespace: DEFAULT},
			Spec: hyperspikeiov1.UserSpec{Bot: true, Email: "bot@example.com", Instance: instance(),
				Tokens: []hyperspikeiov1.AccessToken{{Name: tokenName, Scopes: []string{"write:repository", "write:issue"}}}}}
		create(user)
		user.Status.Provisioned = true
		Expect(k8sClient.Status().Update(ctx, user)).To(Succeed())
		create(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: botName + "-" + tokenName + "-token", Namespace: DEFAULT},
			Data: map[string][]byte{runnerTokenKey: []byte("bot-token")}})
		runner := &hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: runnerName, Namespace: DEFAULT},
			Spec: hyperspikeiov1.RunnerSpec{Org: &hyperspikeiov1.OrgRef{Name: agentOrg}, Labels: []string{"agent:kubernetes://ghcr.io/example/agent"},
				Backend: hyperspikeiov1.RunnerBackendKubernetes, Agent: &hyperspikeiov1.RunnerAgent{}}}
		create(runner)
		runner.Status.URL = faForgeURL
		meta.SetStatusCondition(&runner.Status.Conditions, metav1.Condition{Type: conditionReady,
			Status: metav1.ConditionTrue, Reason: reasonSynced})
		Expect(k8sClient.Status().Update(ctx, runner)).To(Succeed())
		f.update(func(f *fakeAgentForge) {
			f.orgRunners[agentOrg] = []fakeAgentRunner{{name: runnerName + "-0." + DEFAULT, labels: []string{faAgent}}}
		})
		newRepo(DEFAULT, mainRepo, hyperspikeiov1.ForgeAgentRef{Name: agentName})
	}

	for _, forgejo := range []bool{false, true} {
		forge := map[bool]string{false: "Gitea", true: "Forgejo"}[forgejo]

		Context("on "+forge, func() {
			BeforeEach(func() { setup(forgejo) })

			It("makes the home repository, its workflow and the fork, and starts the agent on a labelled issue once", func() {
				newAgent(nil)
				agent, res, err := reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(res.RequeueAfter).To(BeZero(), "the home Repo is watched")
				Expect(controllerutil.ContainsFinalizer(agent, forgeAgentFinalizer)).To(BeTrue())
				Expect(ready(agent).Reason).To(Equal(reasonAgentHomeRepoNotReady))
				Expect(agent.Status.ObservedGeneration).To(Equal(agent.Generation))

				home := &hyperspikeiov1.Repo{}
				Expect(k8sClient.Get(ctx, homeKey, home)).To(Succeed())
				Expect(metav1.IsControlledBy(home, agent)).To(BeTrue())
				Expect(home.Spec.Name).To(Equal(faAgent))
				Expect(home.Spec.Private).To(BeTrue())
				Expect(home.Spec.Org.Name).To(Equal(agentOrg))
				Expect(*home.Spec.Settings.HasActions).To(BeTrue())
				Expect(home.Spec.BranchProtections).To(ConsistOf(hyperspikeiov1.BranchProtection{
					Rule: forgeAgentHomeBranch, EnablePush: true, PushAllowlistUsers: []string{"root"}}))
				Expect(home.Spec.Actions.Secrets).To(HaveLen(1))
				Expect(home.Spec.Actions.Secrets[0].Name).To(Equal(forgeAgentTokenSecret))
				Expect(home.Spec.Actions.Secrets[0].SecretKeyRef.Name).To(Equal(botName + "-" + tokenName + "-token"))
				vars := map[string]string{}
				for _, v := range home.Spec.Actions.Variables {
					vars[v.Name] = v.Value
				}
				Expect(vars).To(HaveKeyWithValue("FORGE", faForgeURL))
				Expect(vars).To(HaveKeyWithValue("BOT", botName))
				Expect(vars).To(HaveKeyWithValue("AGENT_ORG", agentOrg))
				Expect(vars).To(HaveKeyWithValue("AGENT_REPOS", mainOrg+"/"+mainRepo))
				Expect(vars).To(HaveKeyWithValue("AGENT_COMMAND", `["claude","-p"]`))
				Expect(vars).To(HaveKeyWithValue("AGENT_PROMPT", defaultAgentPrompt))

				markHomeReady()
				f.update(func(f *fakeAgentForge) {
					f.repos[strings.ToLower(mainOrg+"/"+mainRepo)].issues = []fakeAgentIssue{
						{number: 7, labels: []string{faAgent}},
						{number: 3, labels: []string{faAgent}},
						{number: 4, labels: []string{"bug"}},
						{number: 5, labels: []string{faAgent}, pull: true},
					}
				})
				agent, res, err = reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready(agent).Status).To(Equal(metav1.ConditionTrue), ready(agent).Message)
				Expect(res.RequeueAfter).To(Equal(forgeAgentPoll), "labelled issues are polled")
				Expect(agent.Status.HomeRepo).To(Equal(agentOrg + "/agent"))

				homeRepo := f.repo(agentOrg + "/agent")
				Expect(homeRepo.files).To(HaveKeyWithValue(forgeAgentWorkflowPath, renderAgentWorkflow(faAgent)))
				Expect(agent.Status.WorkflowSHA).To(Equal(gitBlobSHA(renderAgentWorkflow(faAgent))))

				fork := f.repo(forkFull)
				Expect(fork).NotTo(BeNil())
				Expect(fork.fork).To(BeTrue())
				Expect(fork.hasActions).To(BeFalse(), "the fork's own workflows never run")
				Expect(fork.collaborators).To(HaveKeyWithValue(botName, "write"))
				Expect(agent.Status.Repos).To(ConsistOf(hyperspikeiov1.ForgeAgentRepoStatus{
					Namespace: DEFAULT, Name: mainRepo, Repository: mainOrg + "/" + mainRepo,
					Fork: forkFull, Reason: reasonAgentAdmitted}))

				Expect(f.dispatched()).To(Equal([]map[string]any{
					{"ref": forgeAgentHomeBranch, "inputs": map[string]any{faRepoKey: mainOrg + "/" + mainRepo, "issue": "3"}},
					{"ref": forgeAgentHomeBranch, "inputs": map[string]any{faRepoKey: mainOrg + "/" + mainRepo, "issue": "7"}},
				}), "oldest first, and only labelled issues")
				Expect(f.repo(forkFull).branches).To(HaveKey("agent-issue-3"))
				Expect(f.repo(forkFull).branches).To(HaveKey("agent-issue-7"))
				Expect(agent.Status.Dispatched).To(Equal(int64(2)))
				Expect(agent.Status.LastDispatchTime).NotTo(BeNil())

				agent, _, err = reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(f.dispatched()).To(HaveLen(2), "a claimed issue isn't started again")
				Expect(agent.Status.Dispatched).To(Equal(int64(2)))

				By("writing back a workflow someone changed")
				f.update(func(f *fakeAgentForge) {
					f.repos[strings.ToLower(agentOrg+"/agent")].files[forgeAgentWorkflowPath] = "on: push\n"
				})
				_, _, err = reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(f.repo(agentOrg + "/agent").files).To(HaveKeyWithValue(forgeAgentWorkflowPath, renderAgentWorkflow(faAgent)))
			})

			It("releases the claim when the task doesn't start", func() {
				newAgent(nil)
				f.update(func(f *fakeAgentForge) {
					f.repos[strings.ToLower(mainOrg+"/"+mainRepo)].issues = []fakeAgentIssue{{number: 9, labels: []string{faAgent}}}
					f.failDispatch = true
				})
				_, _, err := reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				markHomeReady()
				_, _, err = reconcileAgent()
				Expect(err).To(HaveOccurred())
				Expect(f.repo(forkFull).branches).NotTo(HaveKey("agent-issue-9"))

				f.update(func(f *fakeAgentForge) { f.failDispatch = false })
				agent, _, err := reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(f.dispatched()).To(HaveLen(1))
				Expect(agent.Status.Dispatched).To(Equal(int64(1)))
			})

			It("doesn't start while a runner outside the sandbox could take its jobs", func() {
				newAgent(nil)
				f.update(func(f *fakeAgentForge) {
					f.repos[strings.ToLower(mainOrg+"/"+mainRepo)].issues = []fakeAgentIssue{{number: 1, labels: []string{faAgent}}}
					f.orgRunners[agentOrg] = append(f.orgRunners[agentOrg], fakeAgentRunner{name: faLaptop, labels: []string{faOther}})
				})
				_, _, err := reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				markHomeReady()
				agent, res, err := reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready(agent).Status).To(Equal(metav1.ConditionFalse))
				Expect(ready(agent).Reason).To(Equal(reasonAgentUnsandboxed))
				Expect(ready(agent).Message).To(ContainSubstring(faLaptop))
				Expect(res.RequeueAfter).To(Equal(forgeAgentPoll), "runners have no watch")
				Expect(f.dispatched()).To(BeEmpty())

				By("an instance-wide runner with the agent's label")
				f.update(func(f *fakeAgentForge) {
					f.orgRunners[agentOrg] = f.orgRunners[agentOrg][:1]
					f.instanceRunners = []fakeAgentRunner{{name: faShared, labels: []string{faAgent}}, {name: "ci", labels: []string{"ubuntu-latest"}}}
				})
				agent, _, err = reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready(agent).Reason).To(Equal(reasonAgentUnsandboxed))
				Expect(ready(agent).Message).To(ContainSubstring(faShared))
				Expect(ready(agent).Message).NotTo(ContainSubstring("ci"))

				By("runners the operator can't list")
				f.update(func(f *fakeAgentForge) { f.instanceRunners, f.failRunners = nil, true })
				agent, _, err = reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready(agent).Reason).To(Equal(reasonAgentUnsandboxed))
				Expect(f.dispatched()).To(BeEmpty())

				f.update(func(f *fakeAgentForge) { f.failRunners = false })
				agent, _, err = reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready(agent).Status).To(Equal(metav1.ConditionTrue))
				Expect(f.dispatched()).To(HaveLen(1))
			})

			It("deletes the fork when the Repo opts out, unless a pull request from it is open", func() {
				newAgent(nil)
				readyAgent()
				Expect(f.repo(forkFull)).NotTo(BeNil())

				repo := &hyperspikeiov1.Repo{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: DEFAULT, Name: mainRepo}, repo)).To(Succeed())
				repo.Spec.Agents = nil
				Expect(k8sClient.Update(ctx, repo)).To(Succeed())
				f.update(func(f *fakeAgentForge) {
					f.repos[strings.ToLower(mainOrg+"/"+mainRepo)].pullsFrom = []string{forkFull}
				})
				agent, _, err := reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready(agent).Reason).To(Equal(reasonAgentHomeRepoNotReady),
					"AGENT_REPOS changes first, and the home Repo catches up")
				markHomeReady()
				agent, _, err = reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(f.repo(forkFull)).NotTo(BeNil())
				Expect(agent.Status.Repos).To(HaveLen(1))
				Expect(agent.Status.Repos[0].Reason).To(Equal(reasonAgentForkHasOpenPRs))

				f.update(func(f *fakeAgentForge) { f.repos[strings.ToLower(mainOrg+"/"+mainRepo)].pullsFrom = nil })
				agent, _, err = reconcileAgent()
				Expect(err).NotTo(HaveOccurred())
				Expect(f.repo(forkFull)).To(BeNil())
				Expect(agent.Status.Repos).To(BeEmpty())
			})

			It("refuses a fork name another repository holds", func() {
				newAgent(nil)
				f.addRepo(forkFull)
				agent := readyAgent()
				Expect(agent.Status.Repos).To(HaveLen(1))
				Expect(agent.Status.Repos[0].Reason).To(Equal(reasonAgentForkNameTaken))
				Expect(f.repo(forkFull).fork).To(BeFalse(), "the repository is left alone")
			})
		})
	}

	Context("admission", func() {
		BeforeEach(func() { setup(false) })

		It("admits only its own namespace by default, and others by selector", func() {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: otherNS, Labels: map[string]string{faTeam: "web"}}}
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, ns))).To(Succeed())
			newRepo(otherNS, "fa-site", hyperspikeiov1.ForgeAgentRef{Name: agentName, Namespace: DEFAULT})
			newAgent(nil)
			agent := readyAgent()
			Expect(agent.Status.Repos).To(HaveLen(2))
			other := findAgentRepo(agent.Status.Repos, otherNS, "fa-site")
			Expect(other.Reason).To(Equal(reasonAgentNotAllowed))
			Expect(other.Fork).To(BeEmpty())
			Expect(f.repo(agentOrg + "/" + mainOrg + "-fa-site")).To(BeNil())

			Expect(k8sClient.Get(ctx, key, agent)).To(Succeed())
			agent.Spec.AllowedRepos = &hyperspikeiov1.AllowedRepos{From: hyperspikeiov1.AllowedReposSelector,
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{faTeam: "web"}}}
			Expect(k8sClient.Update(ctx, agent)).To(Succeed())
			_, _, err := reconcileAgent()
			Expect(err).NotTo(HaveOccurred())
			markHomeReady()
			agent, _, err = reconcileAgent()
			Expect(err).NotTo(HaveOccurred())
			Expect(findAgentRepo(agent.Status.Repos, otherNS, "fa-site").Reason).To(Equal(reasonAgentAdmitted))
			Expect(findAgentRepo(agent.Status.Repos, DEFAULT, mainRepo).Reason).To(Equal(reasonAgentNotAllowed),
				"a selector replaces the agent's own namespace")
			Expect(f.repo(agentOrg + "/" + mainOrg + "-fa-site")).NotTo(BeNil())
		})

		DescribeTable("waits on what it names",
			func(mutate func(*hyperspikeiov1.ForgeAgent), prepare func(), reason string) {
				if prepare != nil {
					prepare()
				}
				newAgent(mutate)
				agent, res, err := reconcileAgent()
				expectWaiting(res, err, agent.Status.Conditions, reason)
			},
			Entry("a missing User", func(a *hyperspikeiov1.ForgeAgent) { a.Spec.UserRef.Name = "nobody" }, nil, reasonAgentUserNotFound),
			Entry("a missing Org", func(a *hyperspikeiov1.ForgeAgent) { a.Spec.OrgRef.Name = "nowhere" }, nil, reasonAgentOrgNotFound),
			Entry("a missing Runner", func(a *hyperspikeiov1.ForgeAgent) { a.Spec.RunnerRef.Name = "none" }, nil, reasonAgentRunnerNotFound),
			Entry("a token the User doesn't have", func(a *hyperspikeiov1.ForgeAgent) { a.Spec.Token = faOther }, nil, reasonAgentTokenNotFound),
			Entry("a label a workflow can't hold", func(a *hyperspikeiov1.ForgeAgent) {}, func() {
				runner := &hyperspikeiov1.Runner{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: DEFAULT, Name: runnerName}, runner)).To(Succeed())
				runner.Spec.Labels = []string{"${{ secrets.X }}:host"}
				Expect(k8sClient.Update(ctx, runner)).To(Succeed())
			}, reasonAgentLabelInvalid),
			Entry("a Runner without spec.agent", func(a *hyperspikeiov1.ForgeAgent) { a.Spec.RunnerRef.Name = "fa-plain" }, func() {
				create(&hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: "fa-plain", Namespace: DEFAULT},
					Spec: hyperspikeiov1.RunnerSpec{Org: &hyperspikeiov1.OrgRef{Name: agentOrg}}})
			}, reasonAgentRunnerNotAgent),
			Entry("a Runner of another org", func(a *hyperspikeiov1.ForgeAgent) { a.Spec.RunnerRef.Name = "fa-elsewhere" }, func() {
				create(&hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: "fa-elsewhere", Namespace: DEFAULT},
					Spec: hyperspikeiov1.RunnerSpec{Org: &hyperspikeiov1.OrgRef{Name: mainOrg}, Labels: []string{"agent:host"},
						Backend: hyperspikeiov1.RunnerBackendKubernetes, Agent: &hyperspikeiov1.RunnerAgent{}}})
			}, reasonAgentRunnerNotInOrg),
		)

		It("refuses a User that isn't a bot", func() {
			create(&hyperspikeiov1.User{ObjectMeta: metav1.ObjectMeta{Name: "fa-human", Namespace: DEFAULT},
				Spec: hyperspikeiov1.UserSpec{Email: "h@example.com", Instance: instance(),
					Tokens: []hyperspikeiov1.AccessToken{{Name: tokenName, Scopes: []string{"write:repository"}}}}})
			newAgent(func(a *hyperspikeiov1.ForgeAgent) { a.Spec.UserRef.Name = "fa-human" })
			agent, res, err := reconcileAgent()
			expectWaiting(res, err, agent.Status.Conditions, reasonAgentUserNotBot)
		})

		It("lets go of every fork when deleted", func() {
			newAgent(nil)
			readyAgent()
			Expect(f.repo(forkFull)).NotTo(BeNil())
			agent := &hyperspikeiov1.ForgeAgent{}
			Expect(k8sClient.Get(ctx, key, agent)).To(Succeed())
			Expect(k8sClient.Delete(ctx, agent)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(f.repo(forkFull)).To(BeNil())
			Expect(k8sClient.Get(ctx, key, agent)).NotTo(Succeed())
		})
	})

	Context("with the webhook server", func() {
		BeforeEach(func() { setup(true) })

		It("gives each repository a signed issue_label webhook, and removes it when turned off", func() {
			newAgent(nil)
			r.WebhookURL = "https://forge-operator-webhook.forge-operator.svc:9444"
			readyAgent()
			repo := f.repo(mainOrg + "/" + mainRepo)
			Expect(repo.hooks).To(HaveLen(1))
			var hook map[string]any
			for _, h := range repo.hooks {
				hook = h
			}
			Expect(hook[faType]).To(Equal("forgejo"))
			Expect(hook["events"]).To(ConsistOf("issue_label"))
			cfg := hook["config"].(map[string]any)
			Expect(cfg["url"]).To(Equal("https://forge-operator-webhook.forge-operator.svc:9444/agents/default/" + agentName))
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: DEFAULT, Name: agentName + "-webhook"}, secret)).To(Succeed())
			Expect(cfg["secret"]).To(Equal(string(secret.Data[runnerWebhookSecretKey])))

			_, _, err := reconcileAgent()
			Expect(err).NotTo(HaveOccurred())
			Expect(f.repo(mainOrg+"/"+mainRepo).hooks).To(HaveLen(1), "the webhook isn't made again")

			r.WebhookURL = ""
			agent, _, err := reconcileAgent()
			Expect(err).NotTo(HaveOccurred())
			Expect(f.repo(mainOrg + "/" + mainRepo).hooks).To(BeEmpty())
			Expect(agent.Status.Repos[0].WebhookID).To(BeZero())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: DEFAULT, Name: agentName + "-webhook"}, secret)).NotTo(Succeed())
		})
	})
})
