/*
Copyright 2024.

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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/yaml"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

const (
	testCA    = "-----BEGIN CERTIFICATE-----\nforge\n-----END CERTIFICATE-----\n"
	testRoots = "-----BEGIN CERTIFICATE-----\npublic\n-----END CERTIFICATE-----"
	jobCAPath = "/etc/forge-ca/ca.crt"
	bundle    = "/etc/forge-ca/bundle.crt"
)

// stubSystemRoots makes systemRoots return roots until the returned func
// is called.
func stubSystemRoots(roots string) func() {
	saved := systemRoots
	systemRoots = func() []byte {
		if roots == "" {
			return nil
		}
		return []byte(roots)
	}
	return func() { systemRoots = saved }
}

var _ = Describe("job CA", func() {
	ctx := context.Background()
	const url = "https://gitea.default.svc"
	caTarget := func() runnerTarget {
		t := testTarget(url)
		t.ca = &corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "jobs-ca"}}}
		t.caHash = "abc"
		t.caPEM = []byte(testCA)
		return t
	}
	runner := func(spec hyperspikeiov1.RunnerSpec) *hyperspikeiov1.Runner {
		if spec.Replicas == nil {
			spec.Replicas = new(int32(1))
		}
		return &hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: "jobs", Namespace: DEFAULT}, Spec: spec}
	}
	kube := hyperspikeiov1.RunnerSpec{Backend: hyperspikeiov1.RunnerBackendKubernetes,
		Labels: []string{"ubuntu-latest:kubernetes://docker.gitea.com/runner-images:ubuntu-latest"}}
	config := func(r *hyperspikeiov1.Runner, t runnerTarget, forgejo bool) map[string]any {
		GinkgoHelper()
		cfg, err := runnerConfigYAML(r, t, forgejo)
		Expect(err).NotTo(HaveOccurred())
		out := map[string]any{}
		Expect(yaml.Unmarshal([]byte(cfg), &out)).To(Succeed())
		return out
	}

	BeforeEach(func() { DeferCleanup(stubSystemRoots(testRoots)) })

	Describe("ConfigMap data", func() {
		It("is the CA and the public roots followed by it", func() {
			Expect(jobCAData([]byte(testCA), []byte(testRoots))).To(Equal(map[string]string{
				runnerCAKey:  testCA,
				"bundle.crt": testRoots + "\n" + testCA,
			}))
		})
		It("is the CA alone when the operator has no public roots", func() {
			Expect(jobCAData([]byte(testCA), nil)).To(Equal(map[string]string{runnerCAKey: testCA}))
		})
		It("is nothing without a CA", func() {
			Expect(jobCAData(nil, []byte(testRoots))).To(BeNil())
			Expect(jobCAData([]byte("\n"), []byte(testRoots))).To(BeNil())
		})
	})

	Describe("environment", func() {
		It("points the TLS tools at the bundle and Node at the CA", func() {
			env := map[string]string{}
			for _, e := range jobCAEnv(caTarget()) {
				env[e.Name] = e.Value
			}
			Expect(env).To(Equal(map[string]string{
				"FORGE_CA_CERT": jobCAPath, "NODE_EXTRA_CA_CERTS": jobCAPath,
				"SSL_CERT_FILE": bundle, "GIT_SSL_CAINFO": bundle, "CURL_CA_BUNDLE": bundle, "REQUESTS_CA_BUNDLE": bundle,
			}))
		})
		It("sets only the additive variables without a bundle", func() {
			DeferCleanup(stubSystemRoots(""))
			Expect(jobCAEnv(caTarget())).To(ConsistOf(
				corev1.EnvVar{Name: "FORGE_CA_CERT", Value: jobCAPath},
				corev1.EnvVar{Name: "NODE_EXTRA_CA_CERTS", Value: jobCAPath}))
		})
		It("is nothing without a CA", func() {
			Expect(jobCAEnv(testTarget(url))).To(BeNil())
		})
	})

	Describe("Docker backend config", func() {
		It("bind-mounts the CA into job containers from the daemon", func() {
			for _, forgejo := range []bool{false, true} {
				r := runner(hyperspikeiov1.RunnerSpec{Config: &hyperspikeiov1.RunnerConfig{Network: "host"}})
				c := config(r, caTarget(), forgejo)["container"].(map[string]any)
				Expect(c).To(HaveKeyWithValue("network", "host"))
				Expect(c).To(HaveKeyWithValue("valid_volumes", ConsistOf("/forge-ca")))
				Expect(c["options"]).To(HavePrefix("-v /forge-ca:/etc/forge-ca:ro -e CURL_CA_BUNDLE=" + bundle))
				Expect(c["options"]).To(ContainSubstring("-e SSL_CERT_FILE=" + bundle))
				Expect(c["options"]).To(ContainSubstring("-e NODE_EXTRA_CA_CERTS=" + jobCAPath))
			}
		})
		It("adds nothing without a CA", func() {
			Expect(config(runner(hyperspikeiov1.RunnerSpec{}), testTarget(url), false)).NotTo(HaveKey("container"))
		})
	})

	Describe("Kubernetes backend config", func() {
		It("mounts the ConfigMap into job pods, not through Docker options", func() {
			out := config(runner(kube), caTarget(), false)
			Expect(out).NotTo(HaveKey("container"))
			spec := out["kubernetes"].(map[string]any)["pod_template"].(map[string]any)["spec"].(map[string]any)
			Expect(spec["volumes"]).To(ConsistOf(HaveKeyWithValue("configMap", HaveKeyWithValue("name", "jobs-job-ca"))))
			job := spec["containers"].([]any)[0].(map[string]any)
			Expect(job).To(HaveKeyWithValue("name", "job"))
			Expect(job["volumeMounts"]).To(ConsistOf(HaveKeyWithValue("mountPath", "/etc/forge-ca")))
			Expect(job["env"]).To(ContainElement(HaveKeyWithValue("name", "GIT_SSL_CAINFO")))
		})
		It("leaves the pod template alone without a CA", func() {
			tmpl := config(runner(kube), testTarget(url), false)["kubernetes"].(map[string]any)["pod_template"].(map[string]any)
			Expect(tmpl).NotTo(HaveKey("spec"))
		})
	})

	Describe("runner pod", func() {
		daemonMount := func(c corev1.Container) bool {
			for _, m := range c.VolumeMounts {
				if m.Name == jobCAVolume && m.MountPath == "/forge-ca" && m.ReadOnly {
					return true
				}
			}
			return false
		}
		render := func(r *hyperspikeiov1.Runner, t runnerTarget) corev1.PodSpec {
			tmpl := runnerStatefulSet(r, t).Spec.Template
			applyJobCA(r, t, &tmpl)
			return tmpl.Spec
		}

		It("mounts it into the container running the Docker daemon", func() {
			for _, spec := range []hyperspikeiov1.RunnerSpec{{}, {Rootless: true}, {Rootless: true, UserNamespaces: true}} {
				pod := render(runner(spec), caTarget())
				Expect(pod.Volumes).To(ContainElement(corev1.Volume{Name: jobCAVolume, VolumeSource: jobCAVolumeSource(runner(spec))}))
				if spec.Rootless && !spec.UserNamespaces {
					Expect(daemonMount(pod.Containers[0])).To(BeTrue())
					continue
				}
				Expect(daemonMount(pod.InitContainers[0])).To(BeTrue(), "%+v", spec)
				Expect(daemonMount(pod.Containers[0])).To(BeFalse())
			}
		})
		It("mounts nothing for the Kubernetes backend or without a CA", func() {
			Expect(render(runner(kube), caTarget()).Volumes).NotTo(ContainElement(HaveField("Name", jobCAVolume)))
			Expect(render(runner(hyperspikeiov1.RunnerSpec{}), testTarget(url)).Volumes).NotTo(ContainElement(HaveField("Name", jobCAVolume)))
		})
		It("mounts it into Ephemeral runner pods", func() {
			r := runner(hyperspikeiov1.RunnerSpec{Mode: hyperspikeiov1.RunnerModeEphemeral, Labels: []string{"ubuntu-latest"}})
			tmpl, err := ephemeralTemplate(r, caTarget(), true)
			Expect(err).NotTo(HaveOccurred())
			Expect(daemonMount(tmpl.Spec.InitContainers[0])).To(BeTrue())
		})
	})

	Describe("ConfigMap", func() {
		key := types.NamespacedName{Name: "jobs-job-ca", Namespace: DEFAULT}
		var r *RunnerReconciler
		var rn *hyperspikeiov1.Runner

		BeforeEach(func() {
			r = &RunnerReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
			rn = runner(hyperspikeiov1.RunnerSpec{Org: &hyperspikeiov1.OrgRef{Name: testOrgName}})
			Expect(k8sClient.Create(ctx, rn)).To(Succeed())
			DeferCleanup(func() {
				cleanup(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}})
				cleanup(ctx, &hyperspikeiov1.Runner{ObjectMeta: metav1.ObjectMeta{Name: rn.Name, Namespace: DEFAULT}})
			})
		})

		It("is written with a CA and removed without one", func() {
			Expect(r.upsertRunnerJobCA(ctx, rn, caTarget())).To(Succeed())
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
			Expect(cm.Data).To(HaveKeyWithValue(runnerCAKey, testCA))
			Expect(cm.Data).To(HaveKeyWithValue("bundle.crt", testRoots+"\n"+testCA))
			Expect(metav1.IsControlledBy(cm, rn)).To(BeTrue())

			Expect(r.upsertRunnerJobCA(ctx, rn, testTarget(url))).To(Succeed())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.ConfigMap{}))).To(BeTrue())
		})
	})
})
