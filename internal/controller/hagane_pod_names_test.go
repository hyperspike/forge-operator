package controller

import (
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
