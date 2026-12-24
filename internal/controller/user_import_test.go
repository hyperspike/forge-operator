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
	"net/http"

	g "code.gitea.io/sdk/gitea"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

var _ = Describe("Importing forge accounts", func() {
	ctx := context.Background()
	const (
		bot     = "import-bot"
		person  = "import-person"
		botNS   = "import-app"
		forgeNS = "import-forge"
	)

	BeforeEach(func() {
		for _, ns := range []string{botNS, forgeNS} {
			err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
			if !apierrors.IsAlreadyExists(err) {
				Expect(err).NotTo(HaveOccurred())
			}
		}
	})

	DescribeTable("puts the User", func(instance hyperspikeiov1.InstanceType, want string) {
		usr := &hyperspikeiov1.User{
			ObjectMeta: metav1.ObjectMeta{Name: bot, Namespace: botNS},
			Spec:       hyperspikeiov1.UserSpec{Email: bot + "@example.com", Instance: instance},
		}
		Expect(k8sClient.Create(ctx, usr)).To(Succeed())
		DeferCleanup(func() { cleanup(ctx, usr) })
		// The connection's own forge isn't called; the fake answers for each.
		f := newFakeGitea(map[string]fakeResponse{
			"GET /api/v1/admin/users": {http.StatusOK, []*g.User{
				{UserName: bot, Email: bot + "@example.com"},
				{UserName: person, Email: person + "@example.com", IsAdmin: true},
			}},
		})
		defer f.Close()
		s := &userSync{UserReconciler: &UserReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()},
			h: &hclient.Client{Client: f.client()}}

		Expect(s.importUsers(ctx, usr)).To(Succeed())

		imported := &hyperspikeiov1.User{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: want, Name: person}, imported)).To(Succeed())
		DeferCleanup(func() { cleanup(ctx, imported) })
		Expect(imported.Spec.Admin).To(BeTrue())
		// It still names the same forge.
		Expect(instanceKey(imported.Spec.Instance, imported.Namespace)).To(Equal(instanceKey(instance, botNS)))
		Expect(imported.Spec.Instance.Connection).To(Equal(instance.Connection))
		for _, ns := range []string{botNS, forgeNS} {
			if ns != want {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: person}, &hyperspikeiov1.User{})
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "also imported into %s", ns)
			}
		}
	},
		Entry("beside a Forge in another namespace",
			hyperspikeiov1.InstanceType{Name: "import", Namespace: forgeNS}, forgeNS),
		Entry("beside a Forge in the same namespace",
			hyperspikeiov1.InstanceType{Name: "import"}, botNS),
		Entry("beside the User it's imported with, through a connection",
			hyperspikeiov1.InstanceType{Connection: &hyperspikeiov1.GiteaConnection{
				URL: "https://import.example.com",
				TokenSecretRef: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "import-connection"}, Key: PASSWORD},
			}}, botNS),
	)
})
