//go:build integration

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

package integration

import (
	"context"
	"encoding/base64"
	"net/http"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	g "code.gitea.io/sdk/gitea"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/internal/controller"
)

// A ForgeAgent is reconciled against each forge, with the Repo, Org and
// User reconcilers doing their part, up to starting the home repository's
// workflow on a labelled issue. No runner runs the job here: the e2e suite
// covers the run.
var _ = Describe("ForgeAgent", func() {
	for _, kind := range forgeKinds {
		Context(kind.name, Ordered, func() {
			const (
				agentOrg  = "coder-agent"
				mainOrg   = "platform"
				mainRepo  = "api"
				bot       = "coder-bot"
				agentName = "coder"
				runner    = "coder"
				label     = "coder"
				trigger   = "agent"
				tokenName = "agent-token"
				hookURL   = "http://forge-operator-runner-webhook.forge-operator-system.svc:9444"
			)
			var (
				ctx    context.Context
				f      *forge
				ns     string
				api    *g.Client
				users  *controller.UserReconciler
				orgs   *controller.OrgReconciler
				repos  *controller.RepoReconciler
				agents *controller.ForgeAgentReconciler
			)
			key := func(name string) types.NamespacedName { return types.NamespacedName{Name: name, Namespace: ns} }
			fork := agentOrg + "/" + mainOrg + "-" + mainRepo

			reconcileAgent := func() *hyperv1.ForgeAgent {
				GinkgoHelper()
				_, err := agents.Reconcile(ctx, ctrl.Request{NamespacedName: key(agentName)})
				Expect(err).NotTo(HaveOccurred())
				agent := &hyperv1.ForgeAgent{}
				Expect(k8sClient.Get(ctx, key(agentName), agent)).To(Succeed())
				return agent
			}
			// settle reconciles the agent and its home Repo until the agent
			// is past HomeRepoNotReady.
			settle := func() *hyperv1.ForgeAgent {
				GinkgoHelper()
				var agent *hyperv1.ForgeAgent
				for range 4 {
					agent = reconcileAgent()
					c := meta.FindStatusCondition(agent.Status.Conditions, "Ready")
					if c == nil || c.Reason != "HomeRepoNotReady" {
						return agent
					}
					mustReconcile(ctx, repos, key(agentName+"-home"))
				}
				return agent
			}

			BeforeAll(func() {
				ctx = context.Background()
				var err error
				f, err = startForge(ctx, kind)
				DeferCleanup(f.terminate, context.Background())
				Expect(err).NotTo(HaveOccurred())
				api = f.api()

				ns = "it-agent-" + kind.name
				Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
				git := &hyperv1.Forge{
					ObjectMeta: metav1.ObjectMeta{Name: instanceName, Namespace: ns},
					Spec:       hyperv1.ForgeSpec{Image: envOr(kind.imageEnv, kind.image)},
				}
				Expect(k8sClient.Create(ctx, git)).To(Succeed())
				git.Status.Ready = true
				Expect(k8sClient.Status().Update(ctx, git)).To(Succeed())
				registerForgeURL(git, f.URL)
				Expect(k8sClient.Create(ctx, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: instanceName + "-admin", Namespace: ns},
					Data: map[string][]byte{adminTokenKey: []byte(f.Token),
						"username": []byte(forgeAdmin), adminPasswordKey: []byte(forgeAdminPW)},
				})).To(Succeed())

				scheme := k8sClient.Scheme()
				users = &controller.UserReconciler{Client: k8sClient, Scheme: scheme, Recorder: events.NewFakeRecorder(1000)}
				orgs = &controller.OrgReconciler{Client: k8sClient, Scheme: scheme, Recorder: events.NewFakeRecorder(1000)}
				repos = &controller.RepoReconciler{Client: k8sClient, Scheme: scheme}
				agents = &controller.ForgeAgentReconciler{Client: k8sClient, Scheme: scheme,
					Recorder: events.NewFakeRecorder(1000), WebhookURL: hookURL}

				instance := hyperv1.InstanceType{Name: instanceName}
				for _, org := range []string{agentOrg, mainOrg} {
					Expect(k8sClient.Create(ctx, &hyperv1.Org{ObjectMeta: metav1.ObjectMeta{Name: org, Namespace: ns},
						Spec: hyperv1.OrgSpec{Instance: instance, Visibility: "private"}})).To(Succeed())
					mustReconcile(ctx, orgs, key(org))
				}
				Expect(k8sClient.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: bot, Namespace: ns},
					Spec: hyperv1.UserSpec{Bot: true, Email: bot + "@noreply.example.com", Instance: instance,
						Tokens: []hyperv1.AccessToken{{Name: tokenName,
							Scopes: []string{"write:repository", "read:issue"}}}}})).To(Succeed())
				mustReconcile(ctx, users, key(bot))

				// The Runner's pods don't run here: its status says it is
				// ready, and no runner is registered to the agent's org.
				r := &hyperv1.Runner{ObjectMeta: metav1.ObjectMeta{Name: runner, Namespace: ns},
					Spec: hyperv1.RunnerSpec{Org: &hyperv1.OrgRef{Name: agentOrg}, Backend: hyperv1.RunnerBackendKubernetes,
						Labels: []string{label + ":host"}, Agent: &hyperv1.RunnerAgent{}}}
				Expect(k8sClient.Create(ctx, r)).To(Succeed())
				r.Status.URL = f.URL
				meta.SetStatusCondition(&r.Status.Conditions,
					metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Synced"})
				Expect(k8sClient.Status().Update(ctx, r)).To(Succeed())

				Expect(k8sClient.Create(ctx, &hyperv1.Repo{ObjectMeta: metav1.ObjectMeta{Name: mainRepo, Namespace: ns},
					Spec: hyperv1.RepoSpec{Org: &hyperv1.OrgRef{Name: mainOrg}, AutoInit: true, Private: true,
						Agents: []hyperv1.ForgeAgentRef{{Name: agentName}},
						Labels: []hyperv1.Label{{Name: trigger, Color: "#5319e7"}}}})).To(Succeed())
				mustReconcile(ctx, repos, key(mainRepo))
			})

			It("makes the home repository, its workflow, the fork and the webhook", func() {
				Expect(k8sClient.Create(ctx, &hyperv1.ForgeAgent{ObjectMeta: metav1.ObjectMeta{Name: agentName, Namespace: ns},
					Spec: hyperv1.ForgeAgentSpec{OrgRef: hyperv1.LocalRef{Name: agentOrg}, UserRef: hyperv1.LocalRef{Name: bot},
						Token: tokenName, RunnerRef: hyperv1.LocalRef{Name: runner}, Command: []string{"true"},
						Triggers: []hyperv1.ForgeAgentTrigger{{IssueLabel: trigger}}}})).To(Succeed())

				agent := settle()
				ready := meta.FindStatusCondition(agent.Status.Conditions, "Ready")
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionTrue), ready.Message)
				Expect(agent.Status.HomeRepo).To(Equal(agentOrg + "/agent"))

				home, _, err := api.GetRepo(agentOrg, "agent")
				Expect(err).NotTo(HaveOccurred())
				Expect(home.Private).To(BeTrue())
				file, _, err := api.GetContents(agentOrg, "agent", "main", ".gitea/workflows/forgeagent.yml")
				Expect(err).NotTo(HaveOccurred())
				body, err := base64.StdEncoding.DecodeString(*file.Content)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(body)).To(ContainSubstring("runs-on: " + label))
				Expect(file.SHA).To(Equal(agent.Status.WorkflowSHA))

				// main is the operator's alone: the bot can't push to it.
				protection, _, err := api.GetBranchProtection(agentOrg, "agent", "main")
				Expect(err).NotTo(HaveOccurred())
				Expect(protection.EnablePushWhitelist).To(BeTrue())
				Expect(protection.PushWhitelistUsernames).To(ConsistOf(forgeAdmin))

				forkOwner, forkName := agentOrg, mainOrg+"-"+mainRepo
				fr, _, err := api.GetRepo(forkOwner, forkName)
				Expect(err).NotTo(HaveOccurred())
				Expect(fr.Fork).To(BeTrue())
				Expect(fr.Parent.FullName).To(Equal(mainOrg + "/" + mainRepo))
				Expect(fr.HasActions).To(BeFalse(), "the fork's workflows never run")
				perm, _, err := api.CollaboratorPermission(forkOwner, forkName, bot)
				Expect(err).NotTo(HaveOccurred())
				Expect(perm.Permission).To(Equal(g.AccessModeWrite))

				Expect(agent.Status.Repos).To(HaveLen(1))
				Expect(agent.Status.Repos[0].Fork).To(Equal(fork))
				Expect(agent.Status.Repos[0].Reason).To(Equal("Admitted"))
				hooks, _, err := api.ListRepoHooks(mainOrg, mainRepo, g.ListHooksOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(hooks).To(HaveLen(1))
				Expect(hooks[0].ID).To(Equal(agent.Status.Repos[0].WebhookID))
				Expect(hooks[0].Config["url"]).To(Equal(hookURL + "/agents/" + ns + "/" + agentName))
				Expect(hooks[0].Events).To(ContainElement("issue_label"))

				By("the Repo giving the bot read access")
				mustReconcile(ctx, repos, key(mainRepo))
				repo := &hyperv1.Repo{}
				Expect(k8sClient.Get(ctx, key(mainRepo), repo)).To(Succeed())
				Expect(meta.IsStatusConditionTrue(repo.Status.Conditions, "AgentsAdmitted")).
					To(BeTrue(), "%v", repo.Status.Conditions)
				perm, _, err = api.CollaboratorPermission(mainOrg, mainRepo, bot)
				Expect(err).NotTo(HaveOccurred())
				Expect(perm.Permission).To(Equal(g.AccessModeRead))
			})

			It("claims a labelled issue and starts the workflow on it, once", func() {
				labels, _, err := api.ListRepoLabels(mainOrg, mainRepo, g.ListLabelsOptions{})
				Expect(err).NotTo(HaveOccurred())
				var labelID int64
				for _, l := range labels {
					if l.Name == trigger {
						labelID = l.ID
					}
				}
				Expect(labelID).NotTo(BeZero())
				issue, _, err := api.CreateIssue(mainOrg, mainRepo, g.CreateIssueOption{
					Title: "Add a health endpoint", Body: "With `$(whoami)` in it.", Labels: []int64{labelID}})
				Expect(err).NotTo(HaveOccurred())
				_, _, err = api.CreateIssue(mainOrg, mainRepo, g.CreateIssueOption{Title: "Not for the agent"})
				Expect(err).NotTo(HaveOccurred())

				agent := reconcileAgent()
				Expect(agent.Status.Dispatched).To(Equal(int64(1)))
				Expect(agent.Status.LastDispatchTime).NotTo(BeNil())
				_, resp, err := api.GetRepoBranch(agentOrg, mainOrg+"-"+mainRepo, "agent-issue-"+strconv.FormatInt(issue.Index, 10))
				Expect(err).NotTo(HaveOccurred(), "%v", resp)

				agent = reconcileAgent()
				Expect(agent.Status.Dispatched).To(Equal(int64(1)), "a claimed issue isn't started again")
			})

			It("writes back a workflow changed in the forge", func() {
				file, _, err := api.GetContents(agentOrg, "agent", "main", ".gitea/workflows/forgeagent.yml")
				Expect(err).NotTo(HaveOccurred())
				_, _, err = api.UpdateFile(agentOrg, "agent", ".gitea/workflows/forgeagent.yml", g.UpdateFileOptions{
					FileOptions: g.FileOptions{Message: "change", BranchName: "main"}, SHA: file.SHA,
					Content: base64.StdEncoding.EncodeToString([]byte("on: push\n"))})
				Expect(err).NotTo(HaveOccurred())
				agent := reconcileAgent()
				file, _, err = api.GetContents(agentOrg, "agent", "main", ".gitea/workflows/forgeagent.yml")
				Expect(err).NotTo(HaveOccurred())
				Expect(file.SHA).To(Equal(agent.Status.WorkflowSHA))
			})

			It("lets go of the repository when it opts out", func() {
				repo := &hyperv1.Repo{}
				Expect(k8sClient.Get(ctx, key(mainRepo), repo)).To(Succeed())
				repo.Spec.Agents = nil
				Expect(k8sClient.Update(ctx, repo)).To(Succeed())
				mustReconcile(ctx, repos, key(mainRepo))
				_, resp, err := api.CollaboratorPermission(mainOrg, mainRepo, bot)
				if err == nil {
					// The permission call answers for anyone who can read;
					// the bot is no longer a collaborator.
					isCollab, _, cerr := api.IsCollaborator(mainOrg, mainRepo, bot)
					Expect(cerr).NotTo(HaveOccurred())
					Expect(isCollab).To(BeFalse())
				} else {
					Expect(resp.StatusCode).To(BeNumerically(">=", http.StatusBadRequest))
				}

				agent := settle()
				Expect(agent.Status.Repos).To(BeEmpty())
				_, resp, err = api.GetRepo(agentOrg, mainOrg+"-"+mainRepo)
				Expect(err).To(HaveOccurred())
				Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
				hooks, _, err := api.ListRepoHooks(mainOrg, mainRepo, g.ListHooksOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(hooks).To(BeEmpty())
			})

			It("is deleted cleanly", func() {
				agent := &hyperv1.ForgeAgent{}
				Expect(k8sClient.Get(ctx, key(agentName), agent)).To(Succeed())
				Expect(k8sClient.Delete(ctx, agent)).To(Succeed())
				_, err := agents.Reconcile(ctx, ctrl.Request{NamespacedName: key(agentName)})
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() error { return k8sClient.Get(ctx, key(agentName), agent) }).
					Should(MatchError(ContainSubstring("not found")))
			})
		})
	}
})
