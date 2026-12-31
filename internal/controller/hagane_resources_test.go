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
	"net/http/httptest"
	"strings"
	"time"

	"github.com/google/uuid"
	hapi "github.com/hyperspike/hagane/client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// secretValueKey is the key of a test Secret's one value.
const secretValueKey = "value"

var _ = Describe("Resources on a Hagane", func() {
	ctx := context.Background()
	var (
		c   client.Client
		api *fakeHaganeAPI
		h   *hyperv1.Hagane
	)
	onH := hyperv1.InstanceType{Kind: instanceKindHagane, Name: "hg"}

	BeforeEach(func() {
		api = newFakeHaganeAPI("hgbot_test")
		srv := httptest.NewServer(api)
		DeferCleanup(srv.Close)
		h = haganeSample("hg")
		token := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: DEFAULT},
			Data: map[string][]byte{fieldToken: []byte("hgbot_test\n"), fieldEnterprise: []byte("hg"),
				fieldURL: []byte(srv.URL + "/api/v1")},
		}
		c = fake.NewClientBuilder().WithScheme(haganeScheme()).WithObjects(h, token).
			WithStatusSubresource(&hyperv1.Org{}, &hyperv1.Repo{}, &hyperv1.Runner{}, &hyperv1.OAuthApp{}, &hyperv1.User{}, &hyperv1.MigrateRepo{},
				&hyperv1.Backup{}).Build()
	})

	ready := func(conds []metav1.Condition) *metav1.Condition {
		return apimeta.FindStatusCondition(conds, conditionReady)
	}
	reconcileOrg := func(name string) *hyperv1.Org {
		r := &OrgReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100)}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name, Namespace: DEFAULT}})
		Expect(err).NotTo(HaveOccurred())
		org := &hyperv1.Org{}
		if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: DEFAULT}, org); err != nil {
			return nil
		}
		return org
	}
	reconcileRepo := func(name string) *hyperv1.Repo {
		r := &RepoReconciler{Client: c, Scheme: c.Scheme()}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name, Namespace: DEFAULT}})
		Expect(err).NotTo(HaveOccurred())
		repo := &hyperv1.Repo{}
		if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: DEFAULT}, repo); err != nil {
			return nil
		}
		return repo
	}
	sampleOrg := func() *hyperv1.Org {
		return &hyperv1.Org{
			ObjectMeta: metav1.ObjectMeta{Name: testOrgName, Namespace: DEFAULT},
			Spec: hyperv1.OrgSpec{Instance: onH, FullName: "Acme Corp", Description: "widgets",
				Teams: []hyperv1.Team{
					{Name: "Owners", Members: []string{"ann"}},
					{Name: "Platform Eng", Description: "the platform", Permission: roleAdmin, Members: []string{testBob, "carol"}},
				},
				Webhooks: []hyperv1.Webhook{{URL: "https://ci.example.com/hook", Events: []string{"push", "pull_request"}}},
			},
		}
	}

	It("waits for the operator's token", func() {
		Expect(c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: DEFAULT}})).To(Succeed())
		Expect(c.Create(ctx, sampleOrg())).To(Succeed())
		org := reconcileOrg(testOrgName)
		Expect(ready(org.Status.Conditions).Reason).To(Equal(reasonHaganeNotReady))
		Expect(api.called()).To(BeEmpty())
	})

	It("makes an Org in the enterprise, with its teams and webhooks, and deletes it", func() {
		Expect(c.Create(ctx, sampleOrg())).To(Succeed())
		org := reconcileOrg(testOrgName)
		cond := ready(org.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
		Expect(cond.Message).To(ContainSubstring("no description"))
		Expect(cond.Message).To(ContainSubstring("Owners team isn't made"))
		Expect(org.Status.Provisioned).To(BeTrue())

		Expect(api.orgEnt).To(HaveKeyWithValue(testOrgName, "hg"))
		Expect(api.orgs[testOrgName].Name).To(Equal("Acme Corp"))
		Expect(api.teams[testOrgName]).To(HaveLen(1))
		t := api.teams[testOrgName]["platform-eng"]
		Expect(t.team.Name).To(Equal("Platform Eng"))
		Expect(t.members).To(ConsistOf(testBob, "carol"))
		Expect(org.Status.Teams).To(ConsistOf("Platform Eng"))

		hooks := *api.orgHooks[testOrgName]
		Expect(hooks).To(HaveLen(1))
		Expect(hooks[0].Format).To(Equal(hapi.WebhookGitea))
		Expect(hooks[0].Events).To(ConsistOf("push.*", "pull_request.*"))
		Expect(org.Status.Webhooks).To(HaveLen(1))
		Expect(org.Status.Webhooks[0].HaganeID).To(Equal(hooks[0].Id.String()))

		By("changing nothing the second time")
		api.resetCalls()
		org = reconcileOrg(testOrgName)
		Expect(api.called()).To(BeEmpty())

		By("following the spec's changes")
		org.Spec.FullName = "Acme"
		org.Spec.Teams[1].Members = []string{testBob, "dave"}
		org.Spec.Webhooks[0].Events = []string{"push", "repository"}
		Expect(c.Update(ctx, org)).To(Succeed())
		reconcileOrg(testOrgName)
		Expect(api.orgs[testOrgName].Name).To(Equal("Acme"))
		Expect(api.teams[testOrgName]["platform-eng"].members).To(ConsistOf(testBob, "dave"))
		Expect((*api.orgHooks[testOrgName])[0].Events).To(ConsistOf("push.*", "repository.*"))

		By("deleting a team and a webhook that leave the spec")
		org = &hyperv1.Org{}
		Expect(c.Get(ctx, client.ObjectKey{Name: testOrgName, Namespace: DEFAULT}, org)).To(Succeed())
		org.Spec.Teams = org.Spec.Teams[:1]
		org.Spec.Webhooks = nil
		Expect(c.Update(ctx, org)).To(Succeed())
		org = reconcileOrg(testOrgName)
		Expect(api.teams[testOrgName]).To(BeEmpty())
		Expect(*api.orgHooks[testOrgName]).To(BeEmpty())
		Expect(org.Status.Teams).To(BeEmpty())
		Expect(org.Status.Webhooks).To(BeEmpty())

		By("deleting the org with the Org")
		Expect(c.Delete(ctx, org)).To(Succeed())
		Expect(reconcileOrg(testOrgName)).To(BeNil())
		Expect(api.orgs).NotTo(HaveKey(testOrgName))
	})

	It("links a team to an identity provider's group", func() {
		org := sampleOrg()
		org.Spec.Teams = []hyperv1.Team{{Name: "Eng", IdpGroup: &hyperv1.TeamIdpGroup{Name: "engineering"}}}
		Expect(c.Create(ctx, org)).To(Succeed())
		r := &OrgReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100)}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(org)})
		Expect(err).To(MatchError(ContainSubstring(`no identity provider has sent a group "engineering"`)))

		api.idpGroups = []hapi.IdpGroup{{Id: uuid.New(), DisplayName: "engineering", Idp: "keycloak"},
			{Id: uuid.New(), DisplayName: "engineering", Idp: "okta"}}
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(org)})
		Expect(err).To(MatchError(ContainSubstring("set idpGroup.provider")))

		Expect(c.Get(ctx, client.ObjectKeyFromObject(org), org)).To(Succeed())
		org.Spec.Teams[0].IdpGroup.Provider = "okta"
		Expect(c.Update(ctx, org)).To(Succeed())
		org = reconcileOrg(testOrgName)
		Expect(ready(org.Status.Conditions).Status).To(Equal(metav1.ConditionTrue))
		Expect(api.teams[testOrgName]["eng"].team.IdpGroup.Id).To(Equal(api.idpGroups[1].Id))
		api.resetCalls()
		reconcileOrg(testOrgName)
		Expect(api.called()).To(BeEmpty())
	})

	It("refuses a webhook Hagane can't deliver", func() {
		org := sampleOrg()
		org.Spec.Webhooks[0].Events = []string{"wiki"}
		Expect(c.Create(ctx, org)).To(Succeed())
		r := &OrgReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100)}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(org)})
		Expect(err).To(MatchError(ContainSubstring(`like Gitea's "wiki"`)))
	})

	It("makes a Repo of an Org, with its settings, and deletes it", func() {
		Expect(c.Create(ctx, sampleOrg())).To(Succeed())
		reconcileOrg(testOrgName)
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: DEFAULT},
			Data: map[string][]byte{secretValueKey: []byte("s3cret")}})).To(Succeed())
		repo := &hyperv1.Repo{
			ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: DEFAULT},
			Spec: hyperv1.RepoSpec{
				Org: &hyperv1.OrgRef{Name: testOrgName}, Description: "the site", Private: true, Readme: "Default",
				Topics:        []string{"web"},
				Collaborators: []hyperv1.RepoCollaborator{{User: "erin", Permission: "read"}},
				Teams:         []string{"Platform Eng"},
				DeployKeys:    []hyperv1.DeployKey{{Title: "deploy", PublicKey: "ssh-ed25519 AAAAC3Nza deploy@ci"}},
				Labels:        []hyperv1.Label{{Name: "bug", Color: "#ee0701"}},
				BranchProtections: []hyperv1.BranchProtection{{Rule: "main", RequiredApprovals: 1,
					EnableStatusCheck: true, StatusCheckContexts: []string{"ci/build"}, BlockOnOutdatedBranch: true}},
				Webhooks: []hyperv1.Webhook{{URL: "https://ci.example.com/repo", Events: []string{"push"}}},
				Actions: &hyperv1.ActionsSpec{
					Secrets:   []hyperv1.ActionsSecret{{Name: "TOKEN", SecretKeyRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "ci"}, Key: secretValueKey}}},
					Variables: []hyperv1.ActionsVariable{{Name: "REGION", Value: "eu"}},
				},
			},
		}
		Expect(c.Create(ctx, repo)).To(Succeed())
		repo = reconcileRepo("site")
		cond := ready(repo.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
		Expect(cond.Message).To(ContainSubstring("no readme"))
		Expect(cond.Message).To(ContainSubstring("the protection of main has no blockOnOutdatedBranch"))

		x := api.repos[testOrgName+"/site"]
		Expect(x).NotTo(BeNil())
		Expect(x.repo.Visibility).To(Equal(hapi.Private))
		Expect(*x.repo.Description).To(Equal("the site"))
		Expect(*x.repo.Topics).To(ConsistOf("web"))
		Expect(x.collabs).To(Equal(map[string]string{"erin": "read"}))
		Expect(api.teams[testOrgName]["platform-eng"].repos).To(HaveKeyWithValue("site", roleAdmin))
		Expect(x.keys).To(HaveLen(1))
		Expect(x.keys[0].Write).To(BeFalse())
		Expect(x.labels).To(HaveLen(1))
		Expect(x.labels[0].Color).To(Equal("ee0701"))
		Expect(x.rulesets).To(HaveLen(1))
		Expect(x.rulesets[0].Conditions.RefName.Include).To(ConsistOf("refs/heads/main"))
		types := make([]hapi.RulesetRuleType, 0, len(x.rulesets[0].Rules))
		for _, rule := range x.rulesets[0].Rules {
			types = append(types, rule.Type)
		}
		Expect(types).To(ConsistOf(hapi.Deletion, hapi.NonFastForward, hapi.PullRequest, hapi.RequiredStatusChecks))
		Expect(x.hooks).To(HaveLen(1))
		Expect(x.secrets).To(HaveKeyWithValue("TOKEN", "s3cret"))
		Expect(x.vars).To(HaveKeyWithValue("REGION", "eu"))

		By("changing nothing the second time")
		api.resetCalls()
		repo = reconcileRepo("site")
		Expect(api.called()).To(BeEmpty())

		By("removing what leaves the spec")
		repo.Spec.Topics, repo.Spec.Collaborators, repo.Spec.Teams = nil, nil, nil
		repo.Spec.DeployKeys, repo.Spec.Labels, repo.Spec.BranchProtections = nil, nil, nil
		repo.Spec.Webhooks, repo.Spec.Actions = nil, nil
		Expect(c.Update(ctx, repo)).To(Succeed())
		reconcileRepo("site")
		Expect(*x.repo.Topics).To(BeEmpty())
		Expect(x.collabs).To(BeEmpty())
		Expect(api.teams[testOrgName]["platform-eng"].repos).To(BeEmpty())
		Expect(x.keys).To(BeEmpty())
		Expect(x.labels).To(BeEmpty())
		Expect(x.rulesets).To(BeEmpty())
		Expect(x.hooks).To(BeEmpty())
		Expect(x.secrets).To(BeEmpty())
		Expect(x.vars).To(BeEmpty())

		By("deleting the repository with the Repo")
		repo = &hyperv1.Repo{}
		Expect(c.Get(ctx, client.ObjectKey{Name: "site", Namespace: DEFAULT}, repo)).To(Succeed())
		Expect(c.Delete(ctx, repo)).To(Succeed())
		Expect(reconcileRepo("site")).To(BeNil())
		Expect(api.repos).NotTo(HaveKey(testOrgName + "/site"))
	})

	It("waits for its Org to be made", func() {
		org := sampleOrg()
		Expect(c.Create(ctx, org)).To(Succeed())
		Expect(c.Create(ctx, &hyperv1.Repo{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: DEFAULT},
			Spec: hyperv1.RepoSpec{Org: &hyperv1.OrgRef{Name: testOrgName}}})).To(Succeed())
		repo := reconcileRepo("site")
		Expect(ready(repo.Status.Conditions).Reason).To(Equal("OwnerNotReady"))
		Expect(api.repos).To(BeEmpty())
	})

	It("refuses the kinds Hagane has nothing like", func() {
		Expect(c.Create(ctx, sampleOrg())).To(Succeed())
		runner := &hyperv1.Runner{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: DEFAULT,
			Finalizers: []string{runnerFinalizer}}, Spec: hyperv1.RunnerSpec{Org: &hyperv1.OrgRef{Name: testOrgName}}}
		Expect(c.Create(ctx, runner)).To(Succeed())
		_, err := (&RunnerReconciler{Client: c, Scheme: c.Scheme()}).Reconcile(ctx,
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(runner)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(runner), runner)).To(Succeed())
		Expect(ready(runner.Status.Conditions).Reason).To(Equal(reasonNotSupported))
		Expect(ready(runner.Status.Conditions).Message).To(ContainSubstring("HaganeRunnerScaleSet"))
		Expect(runner.Finalizers).To(BeEmpty())

		app := &hyperv1.OAuthApp{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: DEFAULT},
			Spec: hyperv1.OAuthAppSpec{Instance: onH}}
		Expect(c.Create(ctx, app)).To(Succeed())
		_, err = (&OAuthAppReconciler{Client: c, Scheme: c.Scheme()}).Reconcile(ctx,
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(app)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(app), app)).To(Succeed())
		Expect(ready(app.Status.Conditions).Reason).To(Equal(reasonNotSupported))

		b := &hyperv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: DEFAULT},
			Spec: hyperv1.BackupSpec{Instance: onH}}
		Expect(c.Create(ctx, b)).To(Succeed())
		_, err = (&BackupReconciler{Client: c, Scheme: c.Scheme()}).Reconcile(ctx,
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(b), b)).To(Succeed())
		Expect(b.Status.Phase).To(Equal(hyperv1.BackupFailed))
		Expect(b.Status.Message).To(HavePrefix("NotSupported"))
	})

	reconcileUser := func(r *UserReconciler, name string) (*hyperv1.User, ctrl.Result) {
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name, Namespace: DEFAULT}})
		Expect(err).NotTo(HaveOccurred())
		u := &hyperv1.User{}
		if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: DEFAULT}, u); err != nil {
			return nil, res
		}
		return u, res
	}

	It("binds a bot to its ServiceAccount's SPIFFE ID, and unbinds it", func() {
		Expect(c.Get(ctx, client.ObjectKeyFromObject(h), h)).To(Succeed())
		h.Spec.Spiffe = &hyperv1.HaganeSpiffeSpec{TrustDomain: "prod.example.com",
			SpireControllerManager: &hyperv1.HaganeSpireControllerManager{ClassName: "spire"},
			Bundle:                 hyperv1.HaganeSpiffeBundle{Endpoint: "https://oidc.example.com/keys"}}
		Expect(c.Update(ctx, h)).To(Succeed())
		served := true
		r := &UserReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100), SpireServed: &served}
		Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: "triage", Namespace: DEFAULT},
			Spec: hyperv1.UserSpec{Instance: onH, Bot: true, Spiffe: &hyperv1.UserSpiffe{
				ServiceAccount: &hyperv1.UserSpiffeServiceAccount{Name: "triage-bot"}, Scopes: []string{"issues:write"}}}})).To(Succeed())
		u, _ := reconcileUser(r, "triage")
		Expect(ready(u.Status.Conditions).Status).To(Equal(metav1.ConditionTrue), ready(u.Status.Conditions).Message)
		id := "spiffe://prod.example.com/ns/" + DEFAULT + "/sa/triage-bot"
		Expect(*api.bots["triage"].SpiffeId).To(Equal(id))
		Expect(api.botSpiffeScopes["triage"]).To(ConsistOf("issues:write"))
		Expect(u.Status.Spiffe.ID).To(Equal(id))

		entries := func() []unstructured.Unstructured {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(clusterSPIFFEIDGVK.GroupVersion().WithKind("ClusterSPIFFEIDList"))
			Expect(c.List(ctx, list, client.MatchingLabels{labelSpiffeFor: spiffeRoleUser})).To(Succeed())
			return list.Items
		}
		Expect(entries()).To(HaveLen(1))
		spec := entries()[0].Object["spec"].(map[string]any)
		Expect(spec["spiffeIDTemplate"]).To(Equal(id))
		Expect(spec["workloadSelectorTemplates"]).To(ConsistOf("k8s:ns:"+DEFAULT, "k8s:sa:triage-bot"))
		Expect(spec["className"]).To(Equal("spire"))

		By("changing nothing the second time")
		api.resetCalls()
		reconcileUser(r, "triage")
		Expect(api.called()).NotTo(ContainElement(HavePrefix("PATCH")))

		By("refusing an ID another bot has")
		taken := "spiffe://prod.example.com/ci"
		api.bots["ci-other"] = &hapi.Bot{Login: "ci-other", SpiffeId: &taken}
		u.Spec.Spiffe = &hyperv1.UserSpiffe{ID: taken}
		Expect(c.Update(ctx, u)).To(Succeed())
		u, _ = reconcileUser(r, "triage")
		Expect(ready(u.Status.Conditions).Reason).To(Equal(reasonSPIFFEIDTaken))
		Expect(entries()).To(BeEmpty(), "an id alone registers nothing")

		By("unbinding it when spiffe goes")
		u.Spec.Spiffe = nil
		Expect(c.Update(ctx, u)).To(Succeed())
		u, _ = reconcileUser(r, "triage")
		Expect(ready(u.Status.Conditions).Status).To(Equal(metav1.ConditionTrue))
		Expect(api.bots["triage"].SpiffeId).To(BeNil())
		Expect(u.Status.Spiffe).To(BeNil())
	})

	It("makes a bot an enterprise bot, and keeps its tokens", func() {
		now := time.Now()
		r := &UserReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100), Now: func() time.Time { return now }}
		Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: "ci-bot", Namespace: DEFAULT},
			Spec: hyperv1.UserSpec{Instance: onH, Bot: true, FullName: "CI", Email: "ci@example.com",
				Tokens: []hyperv1.AccessToken{{Name: "ci", Scopes: []string{writeRepository, "actions:read"},
					Repositories: []string{testOrgName + "/site"}}}}})).To(Succeed())
		u, res := reconcileUser(r, "ci-bot")
		cond := ready(u.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
		Expect(cond.Message).To(ContainSubstring("no email"))
		Expect(res.RequeueAfter).To(BeNumerically("~", haganeTokenRotate, time.Minute))
		Expect(api.bots["ci-bot"].DisplayName).To(Equal("CI"))
		toks := api.botTokens["ci-bot"]
		Expect(toks).To(HaveLen(1))
		Expect(*toks[0].Permissions).To(Equal([]string{"repo:read", "repo:write", "pulls:read", "pulls:write", "actions:read"}))
		Expect(*toks[0].Repositories).To(Equal([]string{testOrgName + "/site"}))
		Expect(u.Status.Tokens).To(HaveLen(1))
		Expect(u.Status.Tokens[0].HaganeID).To(Equal(toks[0].Id.String()))
		sec := &corev1.Secret{}
		Expect(c.Get(ctx, client.ObjectKey{Name: "ci-bot-ci-token", Namespace: DEFAULT}, sec)).To(Succeed())
		Expect(string(sec.Data["token"])).To(Equal("hgbot_" + toks[0].Id.String()))
		Expect(string(sec.Data["username"])).To(Equal("ci-bot"))

		By("changing nothing the second time")
		api.resetCalls()
		reconcileUser(r, "ci-bot")
		Expect(api.called()).To(BeEmpty())

		By("replacing the token at 20 days, and revoking the old one after an hour")
		now = now.Add(haganeTokenRotate + time.Minute)
		api.botTokens["ci-bot"][0].CreatedAt = time.Now()
		_, res = reconcileUser(r, "ci-bot")
		toks = api.botTokens["ci-bot"]
		Expect(toks).To(HaveLen(2))
		Expect(toks[0].Revoked).To(BeFalse())
		Expect(res.RequeueAfter).To(BeNumerically("<=", defaultTokenGracePeriod))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).To(Succeed())
		Expect(string(sec.Data["token"])).To(Equal("hgbot_" + toks[1].Id.String()))
		now = now.Add(2 * time.Hour)
		api.botTokens["ci-bot"][1].CreatedAt = now.Add(-2 * time.Hour)
		reconcileUser(r, "ci-bot")
		Expect(api.botTokens["ci-bot"][0].Revoked).To(BeTrue())
		Expect(api.botTokens["ci-bot"][1].Revoked).To(BeFalse())

		By("revoking a token that leaves the spec")
		u, _ = reconcileUser(r, "ci-bot")
		u.Spec.Tokens = nil
		Expect(c.Update(ctx, u)).To(Succeed())
		u, _ = reconcileUser(r, "ci-bot")
		Expect(api.botTokens["ci-bot"][1].Revoked).To(BeTrue())
		Expect(u.Status.Tokens).To(BeEmpty())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).NotTo(Succeed())

		By("deleting the bot with the User")
		Expect(c.Delete(ctx, u)).To(Succeed())
		u, _ = reconcileUser(r, "ci-bot")
		Expect(u).To(BeNil())
		Expect(api.bots).NotTo(HaveKey("ci-bot"))
	})

	It("shapes a bot's token Secret in another namespace with its secretTemplate, and renders it again on rotation", func() {
		const ns = "argocd"
		now := time.Now()
		r := &UserReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100), Now: func() time.Time { return now }}
		inst := onH
		inst.Namespace = DEFAULT
		repoTemplate := &hyperv1.AccessTokenSecretTemplate{
			Labels:      map[string]string{argoSecretType: argoRepository},
			Annotations: map[string]string{"managed-by": "forge-operator"},
			Data: map[string]string{tplTypeKey: tplGit, fieldURL: "{{ .URL }}/infra/infra.git",
				PASSWORD: tplToken, "account": "{{ .Username }}"},
		}
		Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: argoUser, Namespace: ns},
			Spec: hyperv1.UserSpec{Instance: inst, Bot: true,
				Tokens: []hyperv1.AccessToken{{Name: argoTokenName, Scopes: []string{readRepository}, SecretTemplate: repoTemplate}}}})).To(Succeed())
		reconcile := func() *hyperv1.User {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: argoUser, Namespace: ns}})
			Expect(err).NotTo(HaveOccurred())
			u := &hyperv1.User{}
			Expect(c.Get(ctx, client.ObjectKey{Name: argoUser, Namespace: ns}, u)).To(Succeed())
			return u
		}
		u := reconcile()
		Expect(ready(u.Status.Conditions).Status).To(Equal(metav1.ConditionTrue), ready(u.Status.Conditions).Message)
		sec := &corev1.Secret{}
		Expect(c.Get(ctx, client.ObjectKey{Name: "argo-repo-token", Namespace: ns}, sec)).To(Succeed())
		Expect(metav1.IsControlledBy(sec, u)).To(BeTrue())
		tok := "hgbot_" + api.botTokens[argoUser][0].Id.String()
		Expect(sec.Labels).To(HaveKeyWithValue(argoSecretType, argoRepository))
		Expect(sec.Annotations).To(HaveKeyWithValue("managed-by", "forge-operator"))
		Expect(sec.Data).To(Equal(map[string][]byte{fieldToken: []byte(tok), USERNAME: []byte(argoUser),
			tplTypeKey: []byte(tplGit), fieldURL: []byte("https://" + anubisTestHost + "/infra/infra.git"),
			PASSWORD: []byte(tok), "account": []byte(argoUser)}))

		By("rendering the template again when the token rotates")
		now = now.Add(haganeTokenRotate + time.Minute)
		reconcile()
		Expect(api.botTokens[argoUser]).To(HaveLen(2))
		api.botTokens[argoUser][1].CreatedAt = now
		tok = "hgbot_" + api.botTokens[argoUser][1].Id.String()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).To(Succeed())
		Expect(string(sec.Data[fieldToken])).To(Equal(tok))
		Expect(string(sec.Data[PASSWORD])).To(Equal(tok))

		By("rewriting the Secret, without a new token, when the template changes")
		u = reconcile()
		u.Spec.Tokens[0].SecretTemplate = &hyperv1.AccessTokenSecretTemplate{Data: map[string]string{PASSWORD: tplToken}}
		Expect(c.Update(ctx, u)).To(Succeed())
		api.resetCalls()
		reconcile()
		Expect(api.called()).To(BeEmpty(), "no token is minted or revoked")
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).To(Succeed())
		Expect(sec.Labels).NotTo(HaveKey(argoSecretType))
		Expect(sec.Annotations).NotTo(HaveKey("managed-by"))
		Expect(sec.Data).To(Equal(map[string][]byte{fieldToken: []byte(tok), USERNAME: []byte(argoUser), PASSWORD: []byte(tok)}))

		By("leaving the token alone and saying why when the template can't be rendered")
		u = reconcile()
		u.Spec.Tokens[0].SecretTemplate.Data[PASSWORD] = "{{ .Password }}"
		Expect(c.Update(ctx, u)).To(Succeed())
		now = now.Add(haganeTokenRotate + time.Minute)
		u = reconcile()
		cond := ready(u.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonSecretTemplateInvalid))
		Expect(cond.Message).To(ContainSubstring(`map has no entry for key "Password"`))
		Expect(api.botTokens[argoUser]).To(HaveLen(2), "no token is minted")
		Expect(u.Status.Tokens).To(HaveLen(1))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).To(Succeed())
		Expect(string(sec.Data[PASSWORD])).To(Equal(tok))
	})

	It("refuses a scope Hagane has nothing like", func() {
		_, err := haganeScopes([]string{"read:organization"})
		Expect(err).To(MatchError(ContainSubstring("read:organization")))
		s, err := haganeScopes([]string{"read:issue", "all"})
		Expect(err).NotTo(HaveOccurred())
		Expect(s).To(BeNil())
	})

	It("provisions a person through SCIM, and only one it made", func() {
		h.Spec.IdentityProviders = []hyperv1.HaganeIdentityProviderSpec{{Slug: "keycloak"}}
		Expect(c.Update(ctx, h)).To(Succeed())
		r := &UserReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100)}
		Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: "ann", Namespace: DEFAULT},
			Spec: hyperv1.UserSpec{Instance: onH, Email: "ann@example.com", FullName: "Ann"}})).To(Succeed())
		u, _ := reconcileUser(r, "ann")
		Expect(ready(u.Status.Conditions).Reason).To(Equal(reasonHaganeNotReady))
		Expect(ready(u.Status.Conditions).Message).To(ContainSubstring("SCIM token"))

		var srvURL string
		sec := &corev1.Secret{}
		Expect(c.Get(ctx, client.ObjectKey{Name: haganeOperatorToken(h), Namespace: DEFAULT}, sec)).To(Succeed())
		srvURL = strings.TrimSuffix(string(sec.Data[fieldURL]), "/api/v1")
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeScimToken(h), Namespace: DEFAULT},
			Data: map[string][]byte{fieldToken: []byte("hgscim_test"), fieldProvider: []byte("keycloak"),
				fieldURL: []byte(srvURL + "/scim/v2")}})).To(Succeed())
		u, _ = reconcileUser(r, "ann")
		Expect(ready(u.Status.Conditions).Reason).To(Equal(reasonLoginNameRequired))

		u.Spec.LoginName = "f3a9-ann"
		Expect(c.Update(ctx, u)).To(Succeed())
		u, _ = reconcileUser(r, "ann")
		cond := ready(u.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
		Expect(u.Status.ScimID).NotTo(BeEmpty())
		p := api.scim[u.Status.ScimID]
		Expect(p.ExternalID).To(Equal("f3a9-ann"))
		Expect(p.UserName).To(Equal("ann"))
		Expect(p.Emails).To(Equal([]scimEmail{{Value: "ann@example.com", Primary: true}}))
		Expect(p.Active).To(BeTrue())

		By("changing nothing the second time, then following the spec")
		api.resetCalls()
		u, _ = reconcileUser(r, "ann")
		Expect(api.called()).To(BeEmpty())
		u.Spec.FullName = "Ann B."
		Expect(c.Update(ctx, u)).To(Succeed())
		reconcileUser(r, "ann")
		Expect(api.scim[p.ID].DisplayName).To(Equal("Ann B."))

		By("leaving alone a person someone else provisioned")
		api.scim["idp-1"] = &scimUser{ID: "idp-1", ExternalID: "b77-bob", UserName: testBob, Active: true}
		Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: testBob, Namespace: DEFAULT},
			Spec: hyperv1.UserSpec{Instance: onH, Email: "bob@example.com", LoginName: "b77-bob"}})).To(Succeed())
		bob, _ := reconcileUser(r, testBob)
		Expect(ready(bob.Status.Conditions).Reason).To(Equal(reasonManagedByIdentityProvider))
		Expect(c.Delete(ctx, bob)).To(Succeed())
		bob, _ = reconcileUser(r, testBob)
		Expect(bob).To(BeNil())
		Expect(api.scim["idp-1"].Active).To(BeTrue())

		By("deactivating the person with the User")
		u, _ = reconcileUser(r, "ann")
		Expect(c.Delete(ctx, u)).To(Succeed())
		u, _ = reconcileUser(r, "ann")
		Expect(u).To(BeNil())
		Expect(api.scim[p.ID].Active).To(BeFalse())
	})

	It("invites a person to a local account on a Hagane with no identity provider", func() {
		now := time.Now()
		api.now = func() time.Time { return now }
		r := &UserReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100), Now: func() time.Time { return now }}
		Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: "ann", Namespace: DEFAULT},
			Spec: hyperv1.UserSpec{Instance: onH, Email: "ann@example.com", FullName: "Ann", LoginName: "f3a9-ann"}})).To(Succeed())
		u, res := reconcileUser(r, "ann")
		Expect(u.Finalizers).To(ContainElement(userFinalizer))
		cond := ready(u.Status.Conditions)
		Expect(cond.Reason).To(Equal(reasonAwaitingEnrolment), cond.Message)
		Expect(cond.Message).To(ContainSubstring("ann-invite"))
		Expect(res.RequeueAfter).To(Equal(haganeEnrolPoll))
		Expect(api.called()).To(Equal([]string{"POST /enterprises/hg/local-accounts"}))
		Expect(api.scim).To(BeEmpty())
		st := u.Status.LocalAccount
		Expect(st).NotTo(BeNil())
		Expect(st.Invitations).To(Equal(int32(1)))
		Expect(st.Mailed).To(BeTrue())
		Expect(st.SecretName).To(Equal("ann-invite"))
		Expect(st.ExpiresAt.Time).To(BeTemporally("~", now.Add(7*24*time.Hour), time.Second))
		sec := &corev1.Secret{}
		Expect(c.Get(ctx, client.ObjectKey{Name: "ann-invite", Namespace: DEFAULT}, sec)).To(Succeed())
		Expect(metav1.IsControlledBy(sec, u)).To(BeTrue())
		Expect(string(sec.Data[fieldURL])).To(Equal(api.invites["ann"].Url))
		Expect(string(sec.Data[fieldLogin])).To(Equal("ann"))
		first := string(sec.Data[fieldURL])

		By("changing nothing while the invitation is open")
		api.resetCalls()
		reconcileUser(r, "ann")
		Expect(api.called()).To(BeEmpty())

		By("inviting again once it expires unused")
		now = now.Add(7*24*time.Hour + time.Minute)
		u, _ = reconcileUser(r, "ann")
		Expect(api.called()).To(Equal([]string{"POST /enterprises/hg/local-accounts"}))
		Expect(u.Status.LocalAccount.Invitations).To(Equal(int32(2)))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).To(Succeed())
		Expect(string(sec.Data[fieldURL])).NotTo(Equal(first))
		Expect(string(sec.Data[fieldURL])).To(Equal(api.invites["ann"].Url))

		By("inviting again when the link's Secret is deleted")
		Expect(c.Delete(ctx, sec)).To(Succeed())
		u, _ = reconcileUser(r, "ann")
		Expect(u.Status.LocalAccount.Invitations).To(Equal(int32(3)))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).To(Succeed())

		By("inviting again when an owner withdraws the invitation")
		third := string(sec.Data[fieldURL])
		api.withdraw("ann")
		api.resetCalls()
		u, res = reconcileUser(r, "ann")
		Expect(api.called()).To(Equal([]string{"POST /enterprises/hg/local-accounts"}))
		Expect(u.Status.LocalAccount.Invitations).To(Equal(int32(4)))
		Expect(ready(u.Status.Conditions).Reason).To(Equal(reasonAwaitingEnrolment))
		Expect(res.RequeueAfter).To(Equal(haganeEnrolPoll))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).To(Succeed())
		Expect(string(sec.Data[fieldURL])).NotTo(Equal(third))

		By("waiting until the invitation's own expiry, as Hagane gives it")
		now = now.Add(7*24*time.Hour - 5*time.Minute)
		api.resetCalls()
		u, res = reconcileUser(r, "ann")
		Expect(api.called()).To(BeEmpty())
		Expect(res.RequeueAfter).To(Equal(5*time.Minute + time.Second))
		Expect(u.Status.LocalAccount.ExpiresAt.Time).To(BeTemporally("~", api.invites["ann"].ExpiresAt, time.Second))

		By("seeing the person enrolled, and dropping the used link")
		api.enrol("ann")
		u, res = reconcileUser(r, "ann")
		cond = ready(u.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
		Expect(cond.Message).To(ContainSubstring("no loginName"))
		Expect(res.RequeueAfter).To(BeZero())
		Expect(u.Status.LocalAccount.EnrolledAt).NotTo(BeNil())
		Expect(u.Status.LocalAccount.SecretName).To(BeEmpty())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).NotTo(Succeed())

		By("never inviting an enrolled account again, even once an IdP is added")
		h.Spec.IdentityProviders = []hyperv1.HaganeIdentityProviderSpec{{Slug: "dex"}}
		Expect(c.Update(ctx, h)).To(Succeed())
		api.resetCalls()
		now = now.Add(30 * 24 * time.Hour)
		u, _ = reconcileUser(r, "ann")
		Expect(api.called()).To(BeEmpty())
		Expect(ready(u.Status.Conditions).Status).To(Equal(metav1.ConditionTrue))

		By("saying so when an owner disables the account, and never inviting it again")
		api.disable("ann")
		u, res = reconcileUser(r, "ann")
		cond = ready(u.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonLocalAccountDisabled), cond.Message)
		Expect(res.RequeueAfter).To(BeZero())
		Expect(api.called()).To(BeEmpty())
		Expect(u.Status.LocalAccount.Invitations).To(Equal(int32(4)))

		By("ready again once an owner enables it")
		delete(api.disabled, "ann")
		u, _ = reconcileUser(r, "ann")
		Expect(ready(u.Status.Conditions).Status).To(Equal(metav1.ConditionTrue))

		By("disabling the account, not deleting it, when the User goes")
		Expect(c.Delete(ctx, u)).To(Succeed())
		u, _ = reconcileUser(r, "ann")
		Expect(u).To(BeNil())
		Expect(api.called()).To(Equal([]string{"POST /enterprises/hg/local-accounts/ann/disable"}))
		Expect(api.people).To(HaveKey("ann"))
		Expect(api.disabled).To(HaveKey("ann"))
	})

	It("lets an enrolled account's User go when Hagane refuses to disable it", func() {
		rec := events.NewFakeRecorder(100)
		r := &UserReconciler{Client: c, Scheme: c.Scheme(), Recorder: rec}
		Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: "dave", Namespace: DEFAULT},
			Spec: hyperv1.UserSpec{Instance: onH}})).To(Succeed())
		reconcileUser(r, "dave")
		api.enrol("dave")
		u, _ := reconcileUser(r, "dave")
		Expect(ready(u.Status.Conditions).Status).To(Equal(metav1.ConditionTrue))
		for len(rec.Events) > 0 {
			<-rec.Events
		}

		api.passkeyRequired = true
		api.resetCalls()
		Expect(c.Delete(ctx, u)).To(Succeed())
		u, _ = reconcileUser(r, "dave")
		Expect(u).To(BeNil())
		Expect(api.called()).To(Equal([]string{"POST /enterprises/hg/local-accounts/dave/disable"}))
		Expect(api.disabled).NotTo(HaveKey("dave"))
		Expect(rec.Events).To(Receive(And(ContainSubstring("Warning"), ContainSubstring(reasonPasskeyRequired),
			ContainSubstring("stays enabled"))))
	})

	It("leaves alone a local account or invitation it didn't make", func() {
		r := &UserReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100)}
		api.people["gus"] = true
		api.invites["fay"] = &fakeInvite{LocalInvitation: hapi.LocalInvitation{Login: "fay", ExpiresAt: time.Now().Add(time.Hour)},
			ID: uuid.New(), CreatedAt: time.Now()}
		for _, name := range []string{"gus", "fay"} {
			Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
				Spec: hyperv1.UserSpec{Instance: onH}})).To(Succeed())
			u, _ := reconcileUser(r, name)
			Expect(ready(u.Status.Conditions).Reason).To(Equal(reasonLoginTaken))
			Expect(ready(u.Status.Conditions).Message).To(ContainSubstring("didn't make it"))
			Expect(u.Status.LocalAccount).To(BeNil())
			Expect(c.Delete(ctx, u)).To(Succeed())
			u, _ = reconcileUser(r, name)
			Expect(u).To(BeNil())
		}
		Expect(api.called()).To(BeEmpty())
		Expect(api.invites).To(HaveKey("fay"))
		Expect(api.disabled).To(BeEmpty())
	})

	It("says why Hagane refused a local account's invitation", func() {
		r := &UserReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100)}
		api.bots[testBob] = &hapi.Bot{Login: testBob}
		Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: testBob, Namespace: DEFAULT},
			Spec: hyperv1.UserSpec{Instance: onH}})).To(Succeed())
		u, _ := reconcileUser(r, testBob)
		Expect(ready(u.Status.Conditions).Reason).To(Equal(reasonLoginTaken))
		Expect(ready(u.Status.Conditions).Message).To(ContainSubstring("taken by a user, bot"))
		Expect(api.called()).To(Equal([]string{"POST /enterprises/hg/local-accounts"}))
		Expect(u.Status.LocalAccount).To(BeNil())

		Expect(c.Create(ctx, &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: "carol", Namespace: DEFAULT},
			Spec: hyperv1.UserSpec{Instance: onH}})).To(Succeed())
		for _, tc := range []struct {
			set    func()
			reason string
		}{
			{func() { api.localPolicy = string(hapi.LocalAccountsOff) }, reasonLocalAccountsOff},
			{func() { api.localPolicy = string(hapi.LocalAccountsOwners) }, reasonLocalAccountsOwnersOnly},
		} {
			tc.set()
			u, res := reconcileUser(r, "carol")
			cond := ready(u.Status.Conditions)
			Expect(cond.Reason).To(Equal(tc.reason), cond.Message)
			Expect(res.RequeueAfter).To(Equal(haganeLocalRetry))
			Expect(u.Status.LocalAccount).To(BeNil())
		}
		Expect(c.Get(ctx, client.ObjectKey{Name: "carol-invite", Namespace: DEFAULT}, &corev1.Secret{})).NotTo(Succeed())

		By("inviting once Hagane allows it, the passkey policy required notwithstanding")
		api.localPolicy, api.passkeyRequired = "", true
		u, _ = reconcileUser(r, "carol")
		Expect(ready(u.Status.Conditions).Reason).To(Equal(reasonAwaitingEnrolment))
		Expect(u.Status.LocalAccount.Mailed).To(BeFalse())
		Expect(api.invites).To(HaveKey("carol"))

		By("revoking the open invitation when the User goes")
		id := api.invites["carol"].ID
		api.resetCalls()
		Expect(c.Delete(ctx, u)).To(Succeed())
		u, _ = reconcileUser(r, "carol")
		Expect(u).To(BeNil())
		Expect(api.called()).To(Equal([]string{"DELETE /enterprises/hg/local-invitations/" + id.String()}))
		Expect(api.invites).NotTo(HaveKey("carol"))
	})

	reconcileMigrate := func(name string) *hyperv1.MigrateRepo {
		r := &MigrateRepoReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100)}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name, Namespace: DEFAULT}})
		Expect(err).NotTo(HaveOccurred())
		m := &hyperv1.MigrateRepo{}
		if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: DEFAULT}, m); err != nil {
			return nil
		}
		return m
	}

	It("imports a repository from GitHub, and drops the connection", func() {
		Expect(c.Create(ctx, sampleOrg())).To(Succeed())
		reconcileOrg(testOrgName)
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "gh", Namespace: DEFAULT},
			Data: map[string][]byte{secretValueKey: []byte("ghp_x")}})).To(Succeed())
		Expect(c.Create(ctx, &hyperv1.MigrateRepo{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: DEFAULT},
			Spec: hyperv1.MigrateRepoSpec{Org: &hyperv1.OrgRef{Name: testOrgName}, URL: "https://github.com/octo/site.git",
				Service: "github", Private: true, Description: "the site",
				AuthToken: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "gh"}, Key: secretValueKey}}})).To(Succeed())
		m := reconcileMigrate("site")
		Expect(ready(m.Status.Conditions).Reason).To(Equal("Migrating"))
		Expect(api.conns).To(HaveLen(1))
		for _, conn := range api.conns {
			Expect(*conn.Token).To(Equal("ghp_x"))
			Expect(*conn.Host).To(Equal("https://github.com"))
			Expect(*conn.Orgs).To(Equal([]string{testOrgName}))
		}
		imp := api.imports[m.Status.Hagane.Import]
		Expect((*imp.Repos)[0].Source).To(Equal("octo/site"))
		for range 3 {
			m = reconcileMigrate("site")
		}
		cond := ready(m.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
		Expect(imp.State).To(Equal(hapi.ImportStateFinished))
		Expect(api.conns).To(BeEmpty())
		Expect(m.Status.Hagane.Done).To(BeTrue())
		Expect(*api.repos[testOrgName+"/site"].repo.Description).To(Equal("the site"))

		By("deleting the repository with the MigrateRepo")
		Expect(c.Delete(ctx, m)).To(Succeed())
		Expect(reconcileMigrate("site")).To(BeNil())
		Expect(api.repos).NotTo(HaveKey(testOrgName + "/site"))
	})

	It("says when an import fails", func() {
		Expect(c.Create(ctx, sampleOrg())).To(Succeed())
		reconcileOrg(testOrgName)
		api.importFail = "octo/gone"
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "gh", Namespace: DEFAULT},
			Data: map[string][]byte{secretValueKey: []byte("ghp_x")}})).To(Succeed())
		Expect(c.Create(ctx, &hyperv1.MigrateRepo{ObjectMeta: metav1.ObjectMeta{Name: "gone", Namespace: DEFAULT},
			Spec: hyperv1.MigrateRepoSpec{Org: &hyperv1.OrgRef{Name: testOrgName}, URL: "https://github.com/octo/gone",
				Service:   "github",
				AuthToken: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "gh"}, Key: secretValueKey}}})).To(Succeed())
		var m *hyperv1.MigrateRepo
		for range 3 {
			m = reconcileMigrate("gone")
		}
		Expect(ready(m.Status.Conditions).Reason).To(Equal("MigrationFailed"))
		Expect(ready(m.Status.Conditions).Message).To(ContainSubstring("the source is gone"))
	})

	It("clones a plain Git source through a pull mirror, or keeps the mirror", func() {
		Expect(c.Create(ctx, sampleOrg())).To(Succeed())
		reconcileOrg(testOrgName)
		Expect(c.Create(ctx, &hyperv1.MigrateRepo{ObjectMeta: metav1.ObjectMeta{Name: "once", Namespace: DEFAULT},
			Spec: hyperv1.MigrateRepoSpec{Org: &hyperv1.OrgRef{Name: testOrgName}, URL: "https://git.example.com/once.git"}})).To(Succeed())
		Expect(c.Create(ctx, &hyperv1.MigrateRepo{ObjectMeta: metav1.ObjectMeta{Name: "kept", Namespace: DEFAULT},
			Spec: hyperv1.MigrateRepoSpec{Org: &hyperv1.OrgRef{Name: testOrgName}, URL: "https://git.example.com/kept.git", Mirror: true}})).To(Succeed())
		once := reconcileMigrate("once")
		Expect(ready(once.Status.Conditions).Reason).To(Equal("Migrating"))
		Expect(api.repos[testOrgName+"/once"].mirrors).To(HaveLen(1))
		kept := reconcileMigrate("kept")
		Expect(ready(kept.Status.Conditions).Status).To(Equal(metav1.ConditionTrue))

		api.syncMirrors(hapi.MirrorOk)
		once = reconcileMigrate("once")
		Expect(ready(once.Status.Conditions).Status).To(Equal(metav1.ConditionTrue))
		Expect(api.repos[testOrgName+"/once"].mirrors).To(BeEmpty())
		reconcileMigrate("kept")
		Expect(api.repos[testOrgName+"/kept"].mirrors).To(HaveLen(1))
	})

	It("maps names and events", func() {
		Expect(haganeTeamSlug("Platform Eng!")).To(Equal("platform-eng"))
		Expect(haganeTeamSlug("  a__b  ")).To(Equal("a-b"))
		ev, err := haganeEvents([]string{"push", "create", "pull_request_review_approved", "pull_request_sync", "issue_label"})
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(Equal([]string{"push.*", "branch.created", "push.created", "pull_request_review.*",
			"pull_request.*", "issue.*"}))
	})
})

var _ = Describe("The operator's token", func() {
	ctx := context.Background()
	var (
		c client.Client
		r *HaganeReconciler
		h *hyperv1.Hagane
	)
	BeforeEach(func() {
		h = haganeSample("hg")
		c = fake.NewClientBuilder().WithScheme(haganeScheme()).WithObjects(h).
			WithStatusSubresource(&hyperv1.Hagane{}, &batchv1.Job{}, &corev1.Pod{}).Build()
		r = &HaganeReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100)}
	})
	cond := func() *metav1.Condition {
		return apimeta.FindStatusCondition(h.Status.Conditions, conditionOperatorTokenReady)
	}
	jobs := func() []batchv1.Job {
		l := &batchv1.JobList{}
		Expect(c.List(ctx, l, client.InNamespace(DEFAULT))).To(Succeed())
		return l.Items
	}
	// finish completes the one Job, its pod leaving msg.
	finish := func(msg string, ok bool) {
		js := jobs()
		Expect(js).To(HaveLen(1))
		job := js[0]
		t := batchv1.JobComplete
		if !ok {
			t = batchv1.JobFailed
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: t, Status: corev1.ConditionTrue}}
		Expect(c.Status().Update(ctx, &job)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x", Namespace: DEFAULT,
			Labels: map[string]string{batchv1.JobNameLabel: job.Name}}}
		Expect(c.Create(ctx, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: job.Spec.Template.Spec.Containers[0].Name,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: msg}}}}
		Expect(c.Status().Update(ctx, pod)).To(Succeed())
	}

	It("waits for the enterprise, mints, keeps, and mints again when due", func() {
		_, err := r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(cond().Message).To(Equal("waiting for the enterprise"))
		Expect(jobs()).To(BeEmpty())

		h.Status.Enterprise = "hg"
		_, err = r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(cond().Reason).To(Equal(reasonProgressing))
		finish("hgbot_first\n", true)
		wake, err := r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(cond().Status).To(Equal(metav1.ConditionTrue))
		Expect(wake).To(Equal(operatorTokenRotate))
		Expect(jobs()).To(BeEmpty())
		sec := &corev1.Secret{}
		Expect(c.Get(ctx, client.ObjectKey{Name: "hg-operator-token", Namespace: DEFAULT}, sec)).To(Succeed())
		Expect(string(sec.Data[fieldToken])).To(Equal("hgbot_first"))
		Expect(string(sec.Data[fieldEnterprise])).To(Equal("hg"))
		Expect(string(sec.Data[fieldURL])).To(Equal("http://hg.default.svc/api/v1"))

		By("keeping a token that isn't due")
		wake, err = r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(wake).To(BeNumerically(">", operatorTokenRotate-time.Minute))
		Expect(jobs()).To(BeEmpty())

		By("minting again at 20 days")
		sec.Annotations[operatorTokenMintedAt] = time.Now().Add(-21 * 24 * time.Hour).UTC().Format(time.RFC3339)
		Expect(c.Update(ctx, sec)).To(Succeed())
		_, err = r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		finish("hgbot_second", true)
		_, err = r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sec), sec)).To(Succeed())
		Expect(string(sec.Data[fieldToken])).To(Equal("hgbot_second"))
	})

	It("mints the operator's own SCIM token once the provider is in", func() {
		Expect(r.reconcileScimToken(ctx, h)).To(Succeed())
		Expect(apimeta.FindStatusCondition(h.Status.Conditions, conditionScimTokenReady)).To(BeNil())

		h.Spec.IdentityProviders = []hyperv1.HaganeIdentityProviderSpec{{Slug: "keycloak"}}
		Expect(r.reconcileScimToken(ctx, h)).To(Succeed())
		scim := func() *metav1.Condition {
			return apimeta.FindStatusCondition(h.Status.Conditions, conditionScimTokenReady)
		}
		Expect(scim().Message).To(Equal("waiting for the identity provider keycloak"))
		Expect(jobs()).To(BeEmpty())

		h.Status.IdentityProviders = []hyperv1.HaganeIdentityProviderStatus{{Slug: "keycloak", Added: "x"}}
		Expect(r.reconcileScimToken(ctx, h)).To(Succeed())
		Expect(jobs()).To(HaveLen(1))
		Expect(jobs()[0].Spec.Template.Spec.Containers[0].Args).To(ContainElements(
			"scim-token", "keycloak", "--holder", "forge-operator", "--out", "/dev/termination-log"))
		finish("hgscim_abc\n", true)
		Expect(r.reconcileScimToken(ctx, h)).To(Succeed())
		Expect(scim().Status).To(Equal(metav1.ConditionTrue), scim().Message)
		sec := &corev1.Secret{}
		Expect(c.Get(ctx, client.ObjectKey{Name: "hg-scim-token", Namespace: DEFAULT}, sec)).To(Succeed())
		Expect(string(sec.Data[fieldToken])).To(Equal("hgscim_abc"))
		Expect(string(sec.Data[fieldProvider])).To(Equal("keycloak"))
		Expect(string(sec.Data[fieldURL])).To(Equal("http://hg.default.svc/scim/v2"))

		By("keeping it, with no rotation")
		Expect(r.reconcileScimToken(ctx, h)).To(Succeed())
		Expect(jobs()).To(BeEmpty())

		By("refusing a provider that isn't one of the Hagane's")
		h.Spec.ScimProvider = "okta"
		Expect(r.reconcileScimToken(ctx, h)).To(Succeed())
		Expect(scim().Reason).To(Equal("UnknownProvider"))
	})

	It("says when the Job printed no token, or failed", func() {
		h.Status.Enterprise = "hg"
		_, err := r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		finish("hello", true)
		_, err = r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(cond().Reason).To(Equal("Failed"))
		Expect(cond().Message).To(ContainSubstring("printed no token"))

		Expect(c.Delete(ctx, &jobs()[0])).To(Succeed())
		_, err = r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(DEFAULT))).To(Succeed())
		finish("error: no enterprise hg", false)
		_, err = r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(cond().Message).To(ContainSubstring("no enterprise hg"))
	})

	It("names the default enterprise after the Hagane", func() {
		Expect(haganeEnterpriseSlug(haganeSample("Main"))).To(Equal("main"))
		long := haganeSample(strings.Repeat("a", 39) + "-b")
		Expect(haganeEnterpriseSlug(long)).To(Equal(strings.Repeat("a", 39)))
		h.Spec.Enterprise = &hyperv1.HaganeEnterpriseSpec{Slug: testOrgName}
		Expect(haganeEnterpriseSlug(h)).To(Equal(testOrgName))
	})
})
