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

	hapi "github.com/hyperspike/hagane/client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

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
			WithStatusSubresource(&hyperv1.Org{}, &hyperv1.Repo{}, &hyperv1.Runner{}, &hyperv1.OAuthApp{},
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
					{Name: "Platform Eng", Description: "the platform", Permission: roleAdmin, Members: []string{"bob", "carol"}},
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
		Expect(t.members).To(ConsistOf("bob", "carol"))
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
		org.Spec.Teams[1].Members = []string{"bob", "dave"}
		org.Spec.Webhooks[0].Events = []string{"push", "repository"}
		Expect(c.Update(ctx, org)).To(Succeed())
		reconcileOrg(testOrgName)
		Expect(api.orgs[testOrgName].Name).To(Equal("Acme"))
		Expect(api.teams[testOrgName]["platform-eng"].members).To(ConsistOf("bob", "dave"))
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
			Data: map[string][]byte{"value": []byte("s3cret")}})).To(Succeed())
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
					Secrets:   []hyperv1.ActionsSecret{{Name: "TOKEN", SecretKeyRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "ci"}, Key: "value"}}},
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
		Expect(job.Spec.Template.Spec.Containers[0].Args).To(ContainElements("operator-token", "hg", "--out", "/dev/termination-log"))
		t := batchv1.JobComplete
		if !ok {
			t = batchv1.JobFailed
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: t, Status: corev1.ConditionTrue}}
		Expect(c.Status().Update(ctx, &job)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x", Namespace: DEFAULT,
			Labels: map[string]string{batchv1.JobNameLabel: job.Name}}}
		Expect(c.Create(ctx, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: operatorTokenContainer,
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
