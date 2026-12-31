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
	"errors"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// refusingSVIDs gives the fake's SVIDs, except for the IDs it refuses.
type refusingSVIDs struct{ refuse string }

func (s refusingSVIDs) JWT(ctx context.Context, id, aud string) (string, error) {
	if id == s.refuse {
		return "", errors.New("no such SVID")
	}
	return fakeSVIDs{}.JWT(ctx, id, aud)
}

var _ = Describe("HaganeRunnerScaleSet with SPIFFE", func() {
	ctx := context.Background()
	const (
		td  = "prod.example.com"
		aud = "https://git.example.com"
	)
	key := types.NamespacedName{Name: "hrss-sp", Namespace: DEFAULT}
	id := "spiffe://" + td + "/forge-operator/scaleset/" + DEFAULT + "/" + key.Name
	bot := testOrgName + "/scaler-" + DEFAULT + "-" + key.Name
	var (
		hg  *fakeHagane
		api *fakeHaganeAPI
		h   *hyperv1.Hagane
	)

	reconciler := func() *HaganeRunnerScaleSetReconciler {
		served := true
		return &HaganeRunnerScaleSetReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(1000), RotationImage: testOperatorImage, cilium: new(false), SpireServed: &served}
	}
	reconcileOnce := func() *hyperv1.HaganeRunnerScaleSet {
		GinkgoHelper()
		_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		s := &hyperv1.HaganeRunnerScaleSet{}
		if err := k8sClient.Get(ctx, key, s); apierrors.IsNotFound(err) {
			return nil
		}
		return s
	}
	entry := func() *unstructured.Unstructured {
		GinkgoHelper()
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(clusterSPIFFEIDGVK.GroupVersion().WithKind("ClusterSPIFFEIDList"))
		Expect(k8sClient.List(ctx, list, client.MatchingLabels{labelSpiffeHagane: key.Name,
			labelSpiffeFor: spiffeRoleScaleSet})).To(Succeed())
		if len(list.Items) == 0 {
			return nil
		}
		return &list.Items[0]
	}
	cronJob := func() error {
		return k8sClient.Get(ctx, client.ObjectKey{Name: key.Name + "-hagane-token-rotation", Namespace: DEFAULT}, &batchv1.CronJob{})
	}
	newScaleSet := func(mutate func(*hyperv1.HaganeRunnerScaleSetSpec)) *hyperv1.HaganeRunnerScaleSet {
		spec := hyperv1.HaganeRunnerScaleSetSpec{URL: hg.URL, Spiffe: &hyperv1.HaganeScaleSetSpiffe{},
			HaganeRef: &corev1.LocalObjectReference{Name: h.Name}, Org: testOrgName, Labels: []string{testLabel},
			MaxRunners: new(int32(1))}
		if mutate != nil {
			mutate(&spec)
		}
		return &hyperv1.HaganeRunnerScaleSet{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}, Spec: spec}
	}

	BeforeEach(func() {
		hg = newFakeHagane()
		DeferCleanup(hg.Close)
		hg.set(func(f *fakeHagane) { f.tokens["svid:"+id+"|"+aud] = true })
		api = newFakeHaganeAPI("hgbot_test")
		srv := httptest.NewServer(api)
		DeferCleanup(srv.Close)
		base := haganeAPIBase
		haganeAPIBase = func(*hyperv1.Hagane, *corev1.Secret) string { return srv.URL + "/api/v1" }
		DeferCleanup(func() { haganeAPIBase = base })
		prev := operatorSVIDs
		operatorSVIDs = fakeSVIDs{}
		DeferCleanup(func() { operatorSVIDs = prev })

		h = haganeSample("hgsp")
		h.Spec.Spiffe = &hyperv1.HaganeSpiffeSpec{TrustDomain: td,
			SpireControllerManager: &hyperv1.HaganeSpireControllerManager{},
			Bundle:                 hyperv1.HaganeSpiffeBundle{Endpoint: "https://spire-oidc.spire-server.svc/keys"}}
		Expect(k8sClient.Create(ctx, h)).To(Succeed())
		h.Status.Enterprise = "hg"
		h.Status.Spiffe = &hyperv1.HaganeSpiffeStatus{TrustDomain: td, Audience: aud,
			Credential: hyperv1.HaganeCredentialToken}
		Expect(k8sClient.Status().Update(ctx, h)).To(Succeed())
		token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: DEFAULT},
			Data: map[string][]byte{fieldToken: []byte("hgbot_test"), fieldEnterprise: []byte("hg")}}
		Expect(k8sClient.Create(ctx, token)).To(Succeed())
		DeferCleanup(func() {
			s := &hyperv1.HaganeRunnerScaleSet{}
			if k8sClient.Get(ctx, key, s) == nil {
				s.Finalizers = nil
				Expect(client.IgnoreNotFound(k8sClient.Update(ctx, s))).To(Succeed())
			}
			cleanup(ctx, &hyperv1.HaganeRunnerScaleSet{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
			cleanup(ctx, token)
			cleanup(ctx, &hyperv1.Hagane{ObjectMeta: metav1.ObjectMeta{Name: h.Name, Namespace: DEFAULT}})
			if e := entry(); e != nil {
				Expect(k8sClient.Delete(ctx, e)).To(Succeed())
			}
			rotation := metav1.ObjectMeta{Name: key.Name + "-hagane-token-rotation", Namespace: DEFAULT}
			cleanup(ctx, &batchv1.CronJob{ObjectMeta: rotation})
			cleanup(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hrss-sp-token", Namespace: DEFAULT}})
		})
	})

	It("makes its bot, registers its ID, and runs on its SVID with no token or CronJob", func() {
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		s := reconcileOnce()

		By("its ClusterSPIFFEID, for the operator's pod")
		e := entry()
		Expect(e).NotTo(BeNil())
		Expect(e.Object["spec"]).To(HaveKeyWithValue("spiffeIDTemplate", id))

		By("its bot: an owner of the org, its SVIDs narrowed to org:runners")
		Expect(api.orgBots).To(HaveKey(bot))
		Expect(api.orgBots[bot]).To(HaveKeyWithValue("spiffe_id", id))
		Expect(api.orgBots[bot]["spiffe_scopes"]).To(ConsistOf("org:runners"))
		Expect(api.orgRoles[bot]).To(Equal("owner"))

		By("registered with Hagane on its SVID")
		Expect(s.Status.Credential).To(Equal(hyperv1.HaganeCredentialSPIFFE))
		Expect(s.Status.SpiffeID).To(Equal(id))
		Expect(s.Status.ScalerBot).To(Equal(strings.TrimPrefix(bot, testOrgName+"/")))
		Expect(meta.IsStatusConditionTrue(s.Status.Conditions, conditionRegistered)).To(BeTrue())
		Expect(apierrors.IsNotFound(cronJob())).To(BeTrue())

		By("its bot goes with it")
		Expect(k8sClient.Delete(ctx, s)).To(Succeed())
		Expect(reconcileOnce()).To(BeNil())
		Expect(api.orgBots).NotTo(HaveKey(bot))
		Expect(entry()).To(BeNil())
		Expect(hg.deregistered).NotTo(BeEmpty())
	})

	It("drops the CronJob when a scale set on a token moves to SPIFFE", func() {
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hrss-sp-token", Namespace: DEFAULT},
			Data: map[string][]byte{runnerTokenKey: []byte("hgt_scaler")}})).To(Succeed())
		Expect(k8sClient.Create(ctx, newScaleSet(func(s *hyperv1.HaganeRunnerScaleSetSpec) {
			s.Spiffe, s.HaganeRef = nil, nil
			s.CredentialsSecretRef = &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "hrss-sp-token"}, Key: runnerTokenKey}
		}))).To(Succeed())
		s := reconcileOnce()
		Expect(cronJob()).To(Succeed())
		Expect(s.Status.Credential).To(Equal(hyperv1.HaganeCredentialToken))

		s.Spec.CredentialsSecretRef = nil
		s.Spec.Spiffe = &hyperv1.HaganeScaleSetSpiffe{}
		s.Spec.HaganeRef = &corev1.LocalObjectReference{Name: h.Name}
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		s = reconcileOnce()
		Expect(s.Status.Credential).To(Equal(hyperv1.HaganeCredentialSPIFFE))
		Expect(s.Status.CredentialExpiresAt).To(BeNil())
		Expect(apierrors.IsNotFound(cronJob())).To(BeTrue())

		By("and back: the bot and its registration go")
		s.Spec.Spiffe, s.Spec.HaganeRef = nil, nil
		s.Spec.CredentialsSecretRef = &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "hrss-sp-token"}, Key: runnerTokenKey}
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		s = reconcileOnce()
		Expect(s.Status.Credential).To(Equal(hyperv1.HaganeCredentialToken))
		Expect(s.Status.ScalerBot).To(BeEmpty())
		Expect(api.orgBots).NotTo(HaveKey(bot))
		Expect(entry()).To(BeNil())
	})

	It("binds no bot to an ID the operator's pod doesn't hold", func() {
		operatorSVIDs = refusingSVIDs{refuse: id}
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		s := reconcileOnce()
		Expect(meta.FindStatusCondition(s.Status.Conditions, conditionReady).Reason).To(Equal(reasonSVIDUnavailable))
		Expect(api.orgBots).To(BeEmpty())
	})

	DescribeTable("refuses another workload's ID",
		func(other string, external bool) {
			if external {
				h.Spec.Spiffe.SpireControllerManager, h.Spec.Spiffe.External = nil, &hyperv1.HaganeSpiffeExternal{}
				h.Spec.Spiffe.OperatorID = "spiffe://" + td + "/ops/forge-operator"
				Expect(k8sClient.Update(ctx, h)).To(Succeed())
				h.Status.Spiffe.OperatorID = h.Spec.Spiffe.OperatorID
				Expect(k8sClient.Status().Update(ctx, h)).To(Succeed())
			}
			Expect(k8sClient.Create(ctx, newScaleSet(func(s *hyperv1.HaganeRunnerScaleSetSpec) {
				s.Spiffe.ID = other
				if external {
					s.HaganeRef = nil
				}
			}))).To(Succeed())
			s := reconcileOnce()
			Expect(meta.FindStatusCondition(s.Status.Conditions, conditionReady).Reason).To(Equal(reasonSPIFFEIDRefused))
			Expect(api.orgBots).To(BeEmpty())
			Expect(entry()).To(BeNil())
		},
		Entry("the operator's own", "spiffe://"+td+"/forge-operator/hagane/"+DEFAULT+"/hgsp", false),
		Entry("a sandbox's", "spiffe://"+td+"/forge-operator/sandbox/"+DEFAULT+"/agents", false),
		Entry("another namespace's scale set", "spiffe://"+td+"/forge-operator/scaleset/other/hrss", false),
		Entry("one outside the operator's, when it registers", "spiffe://"+td+"/ci/deployer", false),
		Entry("an external operator ID", "spiffe://"+td+"/ops/forge-operator", true),
	)

	It("waits for its Hagane to trust a domain", func() {
		h.Status.Spiffe = nil
		Expect(k8sClient.Status().Update(ctx, h)).To(Succeed())
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		s := reconcileOnce()
		Expect(meta.FindStatusCondition(s.Status.Conditions, conditionReady).Reason).To(Equal(reasonHaganeNotSPIFFE))
		Expect(api.orgBots).To(BeEmpty())
	})

	Describe("a sandbox's identity", func() {
		sandboxID := "spiffe://" + td + "/forge-operator/sandbox/" + DEFAULT + "/" + key.Name
		agentSet := func(ident *hyperv1.RunnerAgentIdentity) *hyperv1.HaganeRunnerScaleSet {
			return newScaleSet(func(s *hyperv1.HaganeRunnerScaleSetSpec) {
				s.Agent = &hyperv1.RunnerAgent{Identity: ident}
				s.DockerInDocker = new(false)
				s.Class = hyperv1.HaganeRunnerAgent
				s.Labels = []string{"agent:host"}
			})
		}
		sandboxEntry := func() *unstructured.Unstructured {
			GinkgoHelper()
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(clusterSPIFFEIDGVK.GroupVersion().WithKind("ClusterSPIFFEIDList"))
			Expect(k8sClient.List(ctx, list, client.MatchingLabels{labelSpiffeHagane: key.Name,
				labelSpiffeFor: spiffeRoleSandbox})).To(Succeed())
			if len(list.Items) == 0 {
				return nil
			}
			return &list.Items[0]
		}
		AfterEach(func() {
			cleanup(ctx, &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: haganeSandboxPolicyName(
				&hyperv1.HaganeRunnerScaleSet{ObjectMeta: metav1.ObjectMeta{Name: key.Name}}), Namespace: DEFAULT}})
			Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(DEFAULT),
				client.MatchingLabels{haganeScaleSetLabel: key.Name}, client.GracePeriodSeconds(0))).To(Succeed())
			if e := sandboxEntry(); e != nil {
				Expect(k8sClient.Delete(ctx, e)).To(Succeed())
			}
		})

		It("registers its pods, and keeps its token files beside the job", func() {
			hg.set(func(f *fakeHagane) { f.queued = 1 })
			Expect(k8sClient.Create(ctx, agentSet(&hyperv1.RunnerAgentIdentity{TokenFiles: []hyperv1.AgentTokenFile{{
				Audience: "https://api.anthropic.com", Path: "/var/run/secrets/anthropic.com/token",
				Env: "ANTHROPIC_IDENTITY_TOKEN_FILE"}}}))).To(Succeed())
			s := reconcileOnce()
			Expect(meta.FindStatusCondition(s.Status.Conditions, conditionReady).Status).To(Equal(metav1.ConditionTrue),
				meta.FindStatusCondition(s.Status.Conditions, conditionReady).Message)

			By("its ClusterSPIFFEID: the scale set's runner pods, as its own sandbox ID")
			e := sandboxEntry()
			Expect(e).NotTo(BeNil())
			spec := e.Object["spec"].(map[string]any)
			Expect(spec["spiffeIDTemplate"]).To(Equal(sandboxID))
			Expect(spec["podSelector"]).To(HaveKeyWithValue("matchLabels",
				HaveKeyWithValue(haganeScaleSetLabel, key.Name)))
			Expect(spec["workloadSelectorTemplates"]).To(ConsistOf("k8s:ns:"+DEFAULT, "k8s:sa:default"))

			By("its pod: the Workload API, and a sidecar writing the token")
			list := &corev1.PodList{}
			Expect(k8sClient.List(ctx, list, client.InNamespace(DEFAULT), client.MatchingLabels{haganeScaleSetLabel: key.Name})).To(Succeed())
			Expect(list.Items).To(HaveLen(1))
			pod := list.Items[0].Spec
			Expect(pod.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
			var csi *corev1.CSIVolumeSource
			for _, v := range pod.Volumes {
				if v.Name == workloadAPIVolume {
					csi = v.CSI
				}
			}
			Expect(csi).NotTo(BeNil())
			Expect(csi.Driver).To(Equal("csi.spiffe.io"))
			Expect(*csi.ReadOnly).To(BeTrue())
			Expect(pod.InitContainers).To(HaveLen(1))
			side := pod.InitContainers[0]
			Expect(side.Image).To(Equal(testOperatorImage))
			Expect(*side.RestartPolicy).To(Equal(corev1.ContainerRestartPolicyAlways))
			Expect(side.Args).To(Equal([]string{SpiffeTokenFilesCommand, "--file",
				"https://api.anthropic.com=" + tokenFilesDir + "/token"}))
			Expect(side.StartupProbe.Exec.Command).To(ContainElement("--check"))
			runner := pod.Containers[0]
			Expect(runner.Env).To(ContainElements(
				corev1.EnvVar{Name: "ANTHROPIC_IDENTITY_TOKEN_FILE", Value: "/var/run/secrets/anthropic.com/token"},
				corev1.EnvVar{Name: spiffeSocketEnv, Value: "unix:///spiffe-workload-api/spire-agent.sock"}))
			Expect(runner.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: tokenFilesVolume,
				MountPath: "/var/run/secrets/anthropic.com", ReadOnly: true}))

			By("its registration goes with it")
			Expect(k8sClient.Delete(ctx, s)).To(Succeed())
			reconcileOnce()
			Expect(sandboxEntry()).To(BeNil())
		})

		It("registers no ID outside its namespace's sandboxes", func() {
			Expect(k8sClient.Create(ctx, agentSet(&hyperv1.RunnerAgentIdentity{
				ID: "spiffe://" + td + "/forge-operator/sandbox/other/agents"}))).To(Succeed())
			s := reconcileOnce()
			Expect(meta.FindStatusCondition(s.Status.Conditions, conditionReady).Reason).To(Equal(reasonSandboxIdentity))
			Expect(sandboxEntry()).To(BeNil())
		})

		It("takes only sandbox IDs, and only on a scale set", func() {
			Expect(k8sClient.Create(ctx, agentSet(&hyperv1.RunnerAgentIdentity{ID: "spiffe://" + td + "/ci/deployer"}))).
				To(MatchError(ContainSubstring("forge-operator/sandbox")))
			r := &hyperv1.Runner{ObjectMeta: metav1.ObjectMeta{Name: "ra", Namespace: DEFAULT},
				Spec: hyperv1.RunnerSpec{Org: &hyperv1.OrgRef{Name: testOrgName}, Backend: "Kubernetes",
					Labels: []string{"agent:host"}, Agent: &hyperv1.RunnerAgent{Identity: &hyperv1.RunnerAgentIdentity{ID: sandboxID}}}}
			Expect(k8sClient.Create(ctx, r)).To(MatchError(ContainSubstring("agent.identity is for a HaganeRunnerScaleSet")))
		})
	})

	It("needs one credential, and spiffe a haganeRef or an id", func() {
		ref := &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "t"}, Key: runnerTokenKey}
		for _, m := range []func(*hyperv1.HaganeRunnerScaleSetSpec){
			func(s *hyperv1.HaganeRunnerScaleSetSpec) { s.CredentialsSecretRef = ref },
			func(s *hyperv1.HaganeRunnerScaleSetSpec) { s.Spiffe = nil },
			func(s *hyperv1.HaganeRunnerScaleSetSpec) { s.HaganeRef = nil },
		} {
			Expect(k8sClient.Create(ctx, newScaleSet(m))).NotTo(Succeed())
		}
		Expect(k8sClient.Create(ctx, newScaleSet(func(s *hyperv1.HaganeRunnerScaleSetSpec) {
			s.HaganeRef = nil
			s.Spiffe.ID = "spiffe://" + td + "/ci/scaler"
		}))).To(Succeed())
	})
})
