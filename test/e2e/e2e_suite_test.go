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

// Package e2e runs the operator against a real cluster: the forge pod,
// Postgres and anvil all start for real, which envtest can't do. It is run by
// hand (make test-e2e) against a development cluster with the operator
// already installed, and at least once before every release. It is too heavy
// for CI's runners. See docs/development.md.
package e2e

import (
	"fmt"
	"os"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// operatorNamespace and operatorDeployment are where dist/install.yaml and
// make deploy put the manager.
const (
	operatorNamespace  = "forge-operator-system"
	operatorDeployment = "forge-operator-controller-manager"
)

// allowedContexts are the kubeconfig contexts the suite runs against without
// E2E_CONTEXT: the minikube profile make minikube creates. The suite creates
// and deletes namespaces, so it refuses any other cluster unless told to.
var allowedContexts = []string{"north"}

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "e2e suite")
}

var _ = BeforeSuite(func() {
	By("checking the kubeconfig context")
	out, err := kubectl("config", "current-context")
	Expect(err).NotTo(HaveOccurred())
	current := strings.TrimSpace(out)
	want := allowedContexts
	if c := os.Getenv("E2E_CONTEXT"); c != "" {
		want = []string{c}
	}
	Expect(want).To(ContainElement(current), fmt.Sprintf(
		"the current context is %q; run make minikube, or set E2E_CONTEXT=%s to use this cluster", current, current))
	kubeContext = current

	By("waiting for the operator to be available")
	_, err = kubectl("wait", "deployment/"+operatorDeployment, "-n", operatorNamespace,
		"--for=condition=Available", "--timeout=2m")
	Expect(err).NotTo(HaveOccurred(),
		"install the operator first: make build-installer IMG=... && kubectl apply -f dist/install.yaml")
})
