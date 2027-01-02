package controller

import (
	"net"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The Pod topology's StatefulSet is refused whole if any of its pod's
// names is invalid: a container port's name is an IANA service name (at
// most 15 characters), a volume's a DNS label.
func TestHaganePodNames(t *testing.T) {
	t.Parallel()
	h := &hyperv1.Hagane{ObjectMeta: metav1.ObjectMeta{Name: "hagane", Namespace: "pod-names"}}
	for _, withHagane := range []bool{false, true} {
		pod := haganePodTemplate(h, withHagane, "hash", "0.47.0", &gitdbSigner{format: signingFormatOpenPGP}).Spec
		for _, c := range append(pod.InitContainers, pod.Containers...) {
			for _, p := range c.Ports {
				if errs := validation.IsValidPortName(p.Name); len(errs) > 0 {
					t.Errorf("withHagane=%v: container %s port %q: %v", withHagane, c.Name, p.Name, errs)
				}
			}
		}
		for _, v := range pod.Volumes {
			if errs := validation.IsDNS1123Label(v.Name); len(errs) > 0 {
				t.Errorf("withHagane=%v: volume %q: %v", withHagane, v.Name, errs)
			}
		}
	}
}

// A pod's containers share localhost, so no two of gitdb's processes may
// listen on the same address, including listeners no port declares, such
// as pprof's. Before each had its own, the router and reconciler failed to
// bind gitdb's default 127.0.0.1:6060, which the node held.
func TestHaganePodListeners(t *testing.T) {
	t.Parallel()
	h := &hyperv1.Hagane{ObjectMeta: metav1.ObjectMeta{Name: "hagane", Namespace: "pod-listeners"}}
	for _, withHagane := range []bool{false, true} {
		pod := haganePodTemplate(h, withHagane, "hash", "0.47.0", &gitdbSigner{format: signingFormatOpenPGP}).Spec
		ports := map[string]string{}
		gitdb := 0
		for _, c := range pod.Containers {
			if c.Name == haganeApp {
				continue
			}
			gitdb++
			env := map[string]string{}
			for _, e := range c.Env {
				env[e.Name] = e.Value
			}
			if _, ok := env[gitdbPprofEnv]; !ok {
				t.Errorf("withHagane=%v: container %s has no %s, so it takes gitdb's shared default", withHagane, c.Name, gitdbPprofEnv)
				continue
			}
			for name, v := range env {
				if !strings.HasSuffix(name, "_LISTEN") && !strings.HasSuffix(name, "_ADDR") || name == "GITDB_AUTHZ_PROVIDER_ADDR" {
					continue
				}
				_, port, err := net.SplitHostPort(v)
				if err != nil {
					continue
				}
				if other, dup := ports[port]; dup {
					t.Errorf("withHagane=%v: %s and %s (%s) both listen on port %s", withHagane, other, c.Name, name, port)
				}
				ports[port] = c.Name + " " + name
			}
		}
		if gitdb != 3 {
			t.Errorf("withHagane=%v: %d gitdb containers, want node, router and reconciler", withHagane, gitdb)
		}
	}
}
