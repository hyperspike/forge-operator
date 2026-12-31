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
	"slices"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The operator's SCIM token on a Hagane: the people Users declare are
// provisioned through one identity provider's SCIM, with a token of the
// operator's own (holder forge-operator), so the IdP's own feed and the
// operator's don't retire each other's tokens.

const (
	conditionScimTokenReady = "ScimTokenReady"
	scimTokenContainer      = "scim-token"
	scimTokenComponent      = "hagane-scim-token" // #nosec G101 -- a name, not a credential
	scimTokenHolder         = "forge-operator"
	fieldProvider           = "provider"
)

func haganeScimToken(h *hyperv1.Hagane) string { return h.Name + "-scim-token" }

// haganeScimProvider is the provider people are provisioned through:
// spec.scimProvider, or the first of identityProviders; "" for none.
func haganeScimProvider(h *hyperv1.Hagane) string {
	if h.Spec.ScimProvider != "" {
		return h.Spec.ScimProvider
	}
	if len(h.Spec.IdentityProviders) > 0 {
		return h.Spec.IdentityProviders[0].Slug
	}
	return ""
}

// haganeScimURL is the SCIM service's root inside the cluster.
func haganeScimURL(h *hyperv1.Hagane) string {
	return "http://" + h.Name + "." + h.Namespace + ".svc/scim/v2"
}

// reconcileScimToken keeps the operator's SCIM token for the provider in
// <name>-scim-token, once the provider is in the Hagane. A Hagane with no
// identity provider has none, and no condition.
func (r *HaganeReconciler) reconcileScimToken(ctx context.Context, h *hyperv1.Hagane) error {
	slug := haganeScimProvider(h)
	if slug == "" {
		apimeta.RemoveStatusCondition(&h.Status.Conditions, conditionScimTokenReady)
		return nil
	}
	if !slices.ContainsFunc(h.Spec.IdentityProviders, func(p hyperv1.HaganeIdentityProviderSpec) bool { return p.Slug == slug }) {
		r.mark(h, conditionScimTokenReady, metav1.ConditionFalse, "UnknownProvider",
			"spec.scimProvider "+slug+" isn't one of spec.identityProviders")
		return nil
	}
	if !slices.ContainsFunc(h.Status.IdentityProviders, func(p hyperv1.HaganeIdentityProviderStatus) bool {
		return p.Slug == slug && p.Added != ""
	}) {
		r.mark(h, conditionScimTokenReady, metav1.ConditionFalse, reasonProgressing, "waiting for the identity provider "+slug)
		return nil
	}
	_, err := r.reconcileMintedToken(ctx, h, mintedToken{
		condition: conditionScimTokenReady, secret: haganeScimToken(h),
		component: scimTokenComponent, container: scimTokenContainer,
		keyField: fieldProvider, key: slug, prefix: "hgscim_", url: haganeScimURL(h),
		args: []string{"scim-token", slug, "--holder", scimTokenHolder, "--out", "/dev/termination-log"},
		what: "forge-operator's SCIM token for the identity provider " + slug,
	})
	return err
}
