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
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/waf/rules"
)

const (
	// wafRepository publishes forge-waf with each operator release.
	wafRepository = "ghcr.io/hyperspike/forge-waf"
	// wafContainer is the WAF's container in the forge pod.
	wafContainer = "waf"
	// wafPort is where the WAF serves the forge's HTTP port in Sidecar
	// placement: the forge's own port, so the Services, Ingress, HTTPRoute
	// and NetworkPolicy keep pointing at it.
	wafPort = 3000
	// wafForgePort is where the forge listens, on loopback, behind a WAF
	// sidecar.
	wafForgePort = 3001
	// wafAdminPort serves the WAF's /healthz, /readyz, /upstream/healthz,
	// /rules and /metrics.
	wafAdminPort     = 9090
	wafAdminPortName = "waf-admin"
	// wafMetricsPortName is the metrics Service's port for the WAF.
	wafMetricsPortName = "waf-metrics"
	// wafRulesDir is where the rules ConfigMap is mounted.
	wafRulesDir    = "/etc/forge-waf/rules"
	wafRulesVolume = "waf-rules"
	// wafTmpVolume is the WAF's /tmp, where Coraza buffers request bodies
	// larger than it keeps in memory.
	wafTmpVolume = "waf-tmp"
	// wafTmpSize bounds wafTmpVolume: room for about 80 bodies at the
	// 12.5 MiB limit at once.
	wafTmpSize = "1Gi"
	// conditionWAFReady reports whether spec.waf's rules compile, reach
	// the WAF, and the WAF serves.
	conditionWAFReady = "WAFReady"
	// wafReloadCheck is how soon the operator looks again while the WAF
	// hasn't loaded the rules it wrote: the kubelet updates a ConfigMap
	// volume within about a minute, with no event to watch.
	wafReloadCheck = 20 * time.Second
)

func wafEnabled(gitea *hyperv1.Forge) bool {
	return gitea.Spec.WAF != nil && gitea.Spec.WAF.Enabled
}

// wafSidecar reports whether the WAF runs in the forge's pod. Sidecar is
// the only placement for now.
func wafSidecar(gitea *hyperv1.Forge) bool {
	return wafEnabled(gitea) && (gitea.Spec.WAF.Placement == "" || gitea.Spec.WAF.Placement == hyperv1.WAFSidecar)
}

// wafRulesName is the ConfigMap holding a Forge's validated rule set.
func wafRulesName(gitea *hyperv1.Forge) string {
	return gitea.Name + "-waf-rules"
}

// wafImage is spec.waf.image, or the forge-waf release matching the
// operator's; builds without a release version use latest.
func wafImage(gitea *hyperv1.Forge) string {
	if img := gitea.Spec.WAF.Image; img != "" {
		return img
	}
	tag := "latest"
	if v := ReleaseVersion(); v != "" {
		tag = v
	}
	return defaultImage(wafRepository + ":" + tag)
}

// wafSetup is crs-setup.conf's settings from the spec, with the API's
// defaults for a Forge written before they existed.
func wafSetup(spec *hyperv1.WAFSpec) rules.Setup {
	s := rules.DefaultSetup()
	if spec.Mode == hyperv1.WAFBlock {
		s.Mode = rules.Block
	}
	if spec.ParanoiaLevel > 0 {
		s.ParanoiaLevel = int(spec.ParanoiaLevel)
	}
	if spec.InboundAnomalyThreshold > 0 {
		s.InboundAnomalyThreshold = int(spec.InboundAnomalyThreshold)
	}
	return s
}

// wafFileUnsafe matches what a rules file name can't hold.
var wafFileUnsafe = regexp.MustCompile(`[^a-z0-9.-]+`)

// wafFileName names rulesFrom entry i in the rules directory: the stage's
// prefix, the entry's position, which orders the files of a stage as the
// list does, and its ConfigMap's name, for whoever reads the directory.
func wafFileName(src hyperv1.WAFRulesSource, i int) string {
	prefix := rules.AfterPrefix
	if src.Stage == hyperv1.WAFBeforeCRS {
		prefix = rules.BeforePrefix
	}
	name := strings.Trim(wafFileUnsafe.ReplaceAllString(strings.ToLower(src.Name), "-"), "-.")
	// A ConfigMap key is at most 253 characters, and a ConfigMap's name can
	// be as long. The position keeps a shortened name unique.
	if limit := wafMaxKey - len(fmt.Sprintf("%s%02d-%s", prefix, i, rules.Ext)); len(name) > limit {
		name = strings.TrimRight(name[:limit], "-.")
	}
	return fmt.Sprintf("%s%02d-%s%s", prefix, i, name, rules.Ext)
}

const (
	// wafMaxKey is the longest ConfigMap key.
	wafMaxKey = 253
	// wafMaxRules is the most rule text the rules ConfigMap holds, under
	// the API server's 1 MiB object limit with room for its metadata.
	wafMaxRules = 1000 << 10
)

// wafRulesSize is the size of set as ConfigMap data.
func wafRulesSize(set rules.Set) int {
	n := 0
	for k, v := range set {
		n += len(k) + len(v)
	}
	return n
}

// wafRuleSet is the rule set spec.waf asks for: crs-setup.conf and each
// rulesFrom entry. sources names each file's ConfigMap and key, for error
// messages. missing explains a ConfigMap or key that doesn't exist.
func (r *ForgeReconciler) wafRuleSet(ctx context.Context, gitea *hyperv1.Forge) (set rules.Set, sources map[string]string, missing string, err error) {
	spec := gitea.Spec.WAF
	setup, err := wafSetup(spec).Render()
	if err != nil {
		return nil, nil, err.Error(), nil
	}
	set = rules.Set{rules.SetupFile: setup}
	sources = map[string]string{rules.SetupFile: "spec.waf"}
	for i, src := range spec.RulesFrom {
		cm := &corev1.ConfigMap{}
		if err := r.Get(ctx, types.NamespacedName{Name: src.Name, Namespace: gitea.Namespace}, cm); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, nil, "", fmt.Errorf("waf: rules ConfigMap: %w", err)
			}
			return nil, nil, fmt.Sprintf("ConfigMap %s, named in spec.waf.rulesFrom, doesn't exist", src.Name), nil
		}
		text, ok := cm.Data[src.Key]
		if !ok {
			return nil, nil, fmt.Sprintf("ConfigMap %s has no key %s for spec.waf.rulesFrom", src.Name, src.Key), nil
		}
		file := wafFileName(src, i)
		set[file] = text
		sources[file] = fmt.Sprintf("ConfigMap %s key %s", src.Name, src.Key)
	}
	return set, sources, "", nil
}

// wafValidation caches compile results by rule set hash, and lets one
// compile run at a time: compiling CRS takes about 100ms and 25 MiB of
// heap, which the operator's memory limit has room for once, not once per
// Forge reconciled in parallel.
type wafValidation struct {
	mu      sync.Mutex
	results map[string]string // rule set hash to its error, "" if it compiles
}

// wafValidator is shared by every reconcile.
var wafValidator = &wafValidation{results: map[string]string{}}

// wafCacheSize bounds the cache; past it, it starts over.
const wafCacheSize = 256

// check compiles set, or returns the result of compiling it before, and
// the error with each file named by its source.
func (v *wafValidation) check(set rules.Set, sources map[string]string) string {
	hash := set.Hash()
	v.mu.Lock()
	defer v.mu.Unlock()
	msg, ok := v.results[hash]
	if !ok {
		waf, err := set.Compile(rules.Options{})
		if err == nil {
			closeWAF(waf)
		} else {
			msg = err.Error()
		}
		if len(v.results) >= wafCacheSize {
			v.results = map[string]string{}
		}
		v.results[hash] = msg
	}
	for file, src := range sources {
		msg = strings.ReplaceAll(msg, file, src)
	}
	return msg
}

// closeWAF releases a validated WAF's resources.
func closeWAF(waf any) {
	if c, ok := waf.(io.Closer); ok {
		_ = c.Close()
	}
}

// upsertWAF validates spec.waf's rule set and writes it to the rules
// ConfigMap, or deletes the ConfigMap when the WAF is off. A rule set
// that can't be built or doesn't compile leaves the ConfigMap as it was,
// so the WAF keeps running the rules it has, and WAFReady says why. It
// reports whether the rules are current, for observeWAF.
func (r *ForgeReconciler) upsertWAF(ctx context.Context, gitea *hyperv1.Forge) (bool, error) {
	if !wafEnabled(gitea) {
		meta.RemoveStatusCondition(&gitea.Status.Conditions, conditionWAFReady)
		gitea.Status.WAF = nil
		return false, r.deleteControlled(ctx, gitea, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: wafRulesName(gitea), Namespace: gitea.Namespace}}, "ConfigMap")
	}
	set, sources, missing, err := r.wafRuleSet(ctx, gitea)
	if err != nil {
		return false, err
	}
	if missing != "" {
		markWAFRules(gitea, "RulesSourceMissing", missing)
		return false, nil
	}
	if n := wafRulesSize(set); n > wafMaxRules {
		// The API server would refuse the ConfigMap, failing every reconcile
		// of the Forge at this step.
		markWAFRules(gitea, "RulesTooLarge", fmt.Sprintf(
			"the rule set is %d KiB, over the %d KiB a ConfigMap holds", n>>10, wafMaxRules>>10))
		return false, nil
	}
	if msg := wafValidator.check(set, sources); msg != "" {
		if c := meta.FindStatusCondition(gitea.Status.Conditions, conditionWAFReady); c == nil || c.Reason != "InvalidRules" || c.Message != wafKept(gitea, msg) {
			r.Recorder.Eventf(gitea, nil, corev1.EventTypeWarning, "InvalidRules", "ValidateWAFRules", "%s", msg)
		}
		markWAFRules(gitea, "InvalidRules", msg)
		return false, nil
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: wafRulesName(gitea), Namespace: gitea.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Labels = labels(gitea.Name)
		cm.Data = set
		return controllerutil.SetControllerReference(gitea, cm, r.Scheme)
	}); err != nil {
		return false, fmt.Errorf("waf: rules ConfigMap: %w", err)
	}
	st := gitea.Status.WAF
	if st == nil {
		st = &hyperv1.WAFStatus{}
		gitea.Status.WAF = st
	}
	st.Placement = hyperv1.WAFSidecar
	st.Mode = hyperv1.WAFDetect
	if gitea.Spec.WAF.Mode == hyperv1.WAFBlock {
		st.Mode = hyperv1.WAFBlock
	}
	st.CRSVersion = rules.CRSVersion
	st.RulesHash = set.Hash()
	return true, nil
}

// wafKept is message, and that the WAF keeps its rules if it has some.
func wafKept(gitea *hyperv1.Forge, message string) string {
	if gitea.Status.WAF != nil && gitea.Status.WAF.RulesHash != "" {
		return message + "; the WAF keeps the rules it runs"
	}
	return message + "; the WAF runs the Core Rule Set and the forge exclusions in Detect mode until they are fixed"
}

// markWAFRules reports rules that can't be written.
func markWAFRules(gitea *hyperv1.Forge, reason, message string) {
	markGitea(gitea, conditionWAFReady, metav1.ConditionFalse, reason, wafKept(gitea, message))
}

// wafLoadedRules asks a WAF's admin port for the rule set it runs. Tests
// replace it.
var wafLoadedRules = func(ctx context.Context, addr string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/rules", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return strings.TrimSpace(string(b)), nil
}

// observeWAF sets WAFReady from the forge pod's WAF container and the
// rule set it reports, once upsertWAF has written current rules. It
// returns how soon to look again while the WAF hasn't loaded them: the
// kubelet's ConfigMap sync has no event. The pod's readiness changing
// requeues the Forge through its StatefulSet.
func (r *ForgeReconciler) observeWAF(ctx context.Context, gitea *hyperv1.Forge, current bool) time.Duration {
	if !wafEnabled(gitea) || !current {
		return 0
	}
	pod := &corev1.Pod{}
	err := r.Get(ctx, types.NamespacedName{Name: statefulSetPodName(gitea.Name, 0), Namespace: gitea.Namespace}, pod)
	if err != nil || !containerReady(pod, wafContainer) || pod.Status.PodIP == "" {
		markGitea(gitea, conditionWAFReady, metav1.ConditionFalse, "Unavailable", "waiting for the forge pod's WAF container")
		return 0
	}
	st := gitea.Status.WAF
	loaded, err := wafLoadedRules(ctx, net.JoinHostPort(pod.Status.PodIP, fmt.Sprint(wafAdminPort)))
	if err != nil {
		markGitea(gitea, conditionWAFReady, metav1.ConditionFalse, "Unavailable", "the WAF's admin port doesn't answer: "+err.Error())
		return wafReloadCheck
	}
	st.LoadedRulesHash = loaded
	if loaded != st.RulesHash {
		// The rules it runs still protect the forge; the change is on its way.
		markGitea(gitea, conditionWAFReady, metav1.ConditionTrue, "Reloading",
			fmt.Sprintf("the WAF runs rules %s; rules %s reach it within about a minute", loaded, st.RulesHash))
		return wafReloadCheck
	}
	// Once each time a rule set reaches the WAF, or it comes up.
	if c := meta.FindStatusCondition(gitea.Status.Conditions, conditionWAFReady); c == nil || c.Reason != "Loaded" {
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Running", "WAFRulesLoaded",
			"WAF in %s mode, rules %s", st.Mode, st.RulesHash)
	}
	markGitea(gitea, conditionWAFReady, metav1.ConditionTrue, "Loaded",
		fmt.Sprintf("the WAF runs rules %s in %s mode with CRS %s", st.RulesHash, st.Mode, st.CRSVersion))
	return 0
}

// containerReady reports whether pod's container name is ready.
func containerReady(pod *corev1.Pod, name string) bool {
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == name {
			return s.Ready
		}
	}
	return false
}

// wafServerConfig is app.ini's [server] listener behind a WAF sidecar: the
// forge serves plain HTTP on loopback, where only the pod reaches it, and
// the WAF serves its port, with TLS when spec.tls is set. ROOT_URL doesn't
// name the port, and LOCAL_ROOT_URL, which git hooks call, follows it to
// the forge directly.
func wafServerConfig() string {
	return fmt.Sprintf("HTTP_ADDR=%s\nHTTP_PORT=%d\nPROTOCOL=http", loopback, wafForgePort)
}

// addWAFSidecar puts the WAF in front of the forge in its pod. The forge
// gives up its http port to the WAF and listens on loopback, which the
// kubelet can't reach, so its liveness probe runs curl, which both the
// Gitea and the Forgejo images ship, against the loopback port inside the
// forge's container. Probing through the WAF would restart the forge, and
// cut its SSH sessions, whenever the WAF is down: a bad image, a crash
// loop, rules that don't compile. anvil checks the admin password at the
// forge directly.
func addWAFSidecar(gitea *hyperv1.Forge, pod *corev1.PodSpec) {
	forge := &pod.Containers[0]
	ports := forge.Ports[:0]
	for _, p := range forge.Ports {
		if p.Name != httpPortName {
			ports = append(ports, p)
		}
	}
	forge.Ports = ports
	forge.LivenessProbe.HTTPGet = nil
	forge.LivenessProbe.Exec = &corev1.ExecAction{Command: []string{
		"curl", "--fail", "--silent", "--show-error", "--output", "/dev/null", "--max-time", "2",
		fmt.Sprintf("http://%s:%d/api/healthz", loopback, wafForgePort),
	}}
	// curl starts within the probe's time, not only its request.
	forge.LivenessProbe.TimeoutSeconds = 3
	anvil := containerNamed(pod.Containers, anvilContainer)
	anvil.Env = append(anvil.Env, corev1.EnvVar{Name: "GITEA_LOOPBACK_PORT", Value: strconv.Itoa(wafForgePort)})

	spec := gitea.Spec.WAF
	args := []string{
		fmt.Sprintf("--listen=:%d", wafPort),
		fmt.Sprintf("--admin-listen=:%d", wafAdminPort),
		fmt.Sprintf("--upstream=http://%s:%d", loopback, wafForgePort),
		"--rules-dir=" + wafRulesDir,
	}
	mounts := []corev1.VolumeMount{
		{Name: wafRulesVolume, MountPath: wafRulesDir, ReadOnly: true},
		{Name: wafTmpVolume, MountPath: tmpDir},
	}
	if gitea.Spec.TLS {
		// The forge's certificate: the WAF answers for the forge's names.
		args = append(args, "--tls-cert="+_CERTS+"/tls.crt", "--tls-key="+_CERTS+"/tls.key")
		mounts = append(mounts, corev1.VolumeMount{Name: TLS, MountPath: _CERTS, ReadOnly: true})
	}
	if len(spec.TrustedProxies) > 0 {
		args = append(args, "--trusted-proxies="+strings.Join(spec.TrustedProxies, ","))
	}
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: path, Port: intstr.FromString(wafAdminPortName),
			}},
			PeriodSeconds: 10,
		}
	}
	c := corev1.Container{
		Name:  wafContainer,
		Image: wafImage(gitea),
		Args:  args,
		Ports: []corev1.ContainerPort{
			{Name: httpPortName, ContainerPort: wafPort, Protocol: corev1.ProtocolTCP},
			{Name: wafAdminPortName, ContainerPort: wafAdminPort, Protocol: corev1.ProtocolTCP},
		},
		VolumeMounts: mounts,
		// Ready once the rules are loaded and the forge answers.
		ReadinessProbe:  probe("/readyz"),
		LivenessProbe:   probe("/healthz"),
		SecurityContext: restrictedContainer(),
	}
	c.SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	if spec.Resources != nil {
		c.Resources = *spec.Resources.DeepCopy()
	}
	pod.Containers = append(pod.Containers, c)
	pod.Volumes = append(pod.Volumes,
		corev1.Volume{Name: wafRulesVolume, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: wafRulesName(gitea)},
			// Until the first valid rule set is written, the WAF runs CRS
			// and the forge exclusions in Detect mode.
			Optional: new(true),
		}}},
		// Bounded, so that many slow uploads, each buffered up to the
		// body limit, can't fill the node's ephemeral storage: past it the
		// kubelet evicts this pod alone.
		corev1.Volume{Name: wafTmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			SizeLimit: new(resource.MustParse(wafTmpSize)),
		}}},
	)
}

// wafConfigMapRefs lists the ConfigMaps spec.waf.rulesFrom names.
func wafConfigMapRefs(gitea *hyperv1.Forge) []string {
	if !wafEnabled(gitea) {
		return nil
	}
	refs := make([]string, 0, len(gitea.Spec.WAF.RulesFrom))
	for _, src := range gitea.Spec.WAF.RulesFrom {
		refs = append(refs, src.Name)
	}
	return refs
}
