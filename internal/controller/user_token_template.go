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
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/template"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// A token's secretTemplate adds labels, annotations and rendered data keys
// to its Secret. The Secret records which labels and annotations came from
// the template, so that those the template drops are removed and nobody
// else's are.
const (
	tokenTemplateLabelsAnnotation      = "hyperspike.io/token-template-labels"      // #nosec G101 -- an annotation name, not a credential
	tokenTemplateAnnotationsAnnotation = "hyperspike.io/token-template-annotations" // #nosec G101 -- an annotation name, not a credential

	reasonSecretTemplateInvalid = "SecretTemplateInvalid"

	// tokenTemplateMaxValue bounds an annotation value or a data template,
	// as the CRD does.
	tokenTemplateMaxValue = 4096
)

// tokenSecretReservedKeys are the data keys the operator writes itself.
var tokenSecretReservedKeys = []string{"token", "username"}

// tokenValues are what a token's data templates are rendered with.
type tokenValues struct {
	token, username string
	// url is the forge's or Hagane's external address; empty when it
	// isn't known, which makes {{ .URL }} an error rather than empty.
	url string
}

func (v tokenValues) vars() map[string]string {
	m := map[string]string{"Token": v.token, "Username": v.username}
	if v.url != "" {
		m["URL"] = v.url
	}
	return m
}

// reservedTokenLabel reports whether label key k is one the operator sets
// on a token Secret.
func reservedTokenLabel(k string) bool {
	_, ok := labels("")[k]
	return ok || strings.HasPrefix(k, "hyperspike.io/")
}

// checkTokenTemplate validates t's secretTemplate as the API server
// would a Secret's, and renders its data with a stand-in token, so that a
// template that can't be rendered is found before a token is made.
func checkTokenTemplate(t *hyperv1.AccessToken, url string) error {
	tpl := t.SecretTemplate
	if tpl == nil {
		return nil
	}
	var errs []error
	for _, k := range slices.Sorted(maps.Keys(tpl.Labels)) {
		for _, msg := range validation.IsQualifiedName(k) {
			errs = append(errs, fmt.Errorf("label %q: %s", k, msg))
		}
		for _, msg := range validation.IsValidLabelValue(tpl.Labels[k]) {
			errs = append(errs, fmt.Errorf("label %q: %s", k, msg))
		}
		if reservedTokenLabel(k) {
			errs = append(errs, fmt.Errorf("label %q is the operator's", k))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(tpl.Annotations)) {
		for _, msg := range validation.IsQualifiedName(strings.ToLower(k)) {
			errs = append(errs, fmt.Errorf("annotation %q: %s", k, msg))
		}
		if strings.HasPrefix(k, "hyperspike.io/") {
			errs = append(errs, fmt.Errorf("annotation %q is the operator's", k))
		}
		if len(tpl.Annotations[k]) > tokenTemplateMaxValue {
			errs = append(errs, fmt.Errorf("annotation %q is longer than %d characters", k, tokenTemplateMaxValue))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(tpl.Data)) {
		for _, msg := range validation.IsConfigMapKey(k) {
			errs = append(errs, fmt.Errorf("data key %q: %s", k, msg))
		}
		if slices.Contains(tokenSecretReservedKeys, k) {
			errs = append(errs, fmt.Errorf("data key %q is the operator's", k))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	_, err := renderTokenData(t, tokenValues{token: "a-token", username: "a-user", url: url})
	return err
}

// renderTokenData renders t's secretTemplate data keys with v.
func renderTokenData(t *hyperv1.AccessToken, v tokenValues) (map[string][]byte, error) {
	if t.SecretTemplate == nil || len(t.SecretTemplate.Data) == 0 {
		return nil, nil
	}
	vars := v.vars()
	out := make(map[string][]byte, len(t.SecretTemplate.Data))
	var errs []error
	for _, k := range slices.Sorted(maps.Keys(t.SecretTemplate.Data)) {
		tmpl, err := template.New(k).Option("missingkey=error").Parse(t.SecretTemplate.Data[k])
		if err != nil {
			errs = append(errs, fmt.Errorf("data key %q: %w", k, err))
			continue
		}
		var b strings.Builder
		if err := tmpl.Execute(&b, vars); err != nil {
			if v.url == "" && strings.Contains(err.Error(), `"URL"`) {
				err = fmt.Errorf("%w (the forge's external address isn't known: set its ingress or gateway host)", err)
			}
			errs = append(errs, fmt.Errorf("data key %q: %w", k, err))
			continue
		}
		out[k] = []byte(b.String())
	}
	return out, errors.Join(errs...)
}

// applyTokenSecret writes token, the username and t's secretTemplate into
// secret, which the caller has already checked is the User's. Labels and
// annotations the template set before and no longer does are removed.
func applyTokenSecret(secret *corev1.Secret, user *hyperv1.User, t *hyperv1.AccessToken, v tokenValues) error {
	rendered, err := renderTokenData(t, v)
	if err != nil {
		return err
	}
	var tplLabels, tplAnnotations map[string]string
	if t.SecretTemplate != nil {
		tplLabels, tplAnnotations = t.SecretTemplate.Labels, t.SecretTemplate.Annotations
	}
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Labels = applyTemplateKeys(secret.Labels, secret.Annotations, tokenTemplateLabelsAnnotation, tplLabels)
	secret.Annotations = applyTemplateKeys(secret.Annotations, secret.Annotations, tokenTemplateAnnotationsAnnotation, tplAnnotations)

	secret.Type = corev1.SecretTypeOpaque
	data := map[string][]byte{"token": []byte(v.token), "username": []byte(user.Name)}
	maps.Copy(data, rendered)
	secret.Data = data
	return nil
}

// applyTemplateKeys sets want's keys in have, removing those the template
// set before, as the annotation record names in notes, and no longer
// does; it records want's keys there. It returns have, made if need be.
func applyTemplateKeys(have, notes map[string]string, record string, want map[string]string) map[string]string {
	if prev := notes[record]; prev != "" {
		for k := range strings.SplitSeq(prev, ",") {
			if _, ok := want[k]; !ok {
				delete(have, k)
			}
		}
	}
	if len(want) == 0 {
		delete(notes, record)
		return have
	}
	if have == nil {
		have = map[string]string{}
	}
	maps.Copy(have, want)
	notes[record] = strings.Join(slices.Sorted(maps.Keys(want)), ",")
	return have
}

// refreshTokenSecret rewrites a token Secret whose token is kept, so that
// a change to the template, or the forge's address, shows without
// replacing the token. secret is the User's, as read from the API server.
func (r *UserReconciler) refreshTokenSecret(ctx context.Context, user *hyperv1.User, secret *corev1.Secret,
	t *hyperv1.AccessToken, url string) error {
	if secret == nil || len(secret.Data["token"]) == 0 {
		return nil
	}
	want := secret.DeepCopy()
	if err := applyTokenSecret(want, user, t, tokenValues{token: string(secret.Data["token"]), username: user.Name, url: url}); err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(want.Labels, secret.Labels) &&
		equality.Semantic.DeepEqual(want.Annotations, secret.Annotations) &&
		equality.Semantic.DeepEqual(want.Data, secret.Data) && want.Type == secret.Type {
		return nil
	}
	return r.Update(ctx, want)
}

// forgeExternalURL is the address users reach the forge at: its ROOT_URL
// for a Forge the operator deploys, once it has a host, or a connection's
// URL. Empty when it isn't known.
func (r *userSync) forgeExternalURL() string {
	if git := r.h.Instance; git != nil {
		if (git.Spec.Gateway != nil && git.Spec.Gateway.Host != "") || git.Spec.Ingress.Host != "" {
			return "https://" + externalHost(git)
		}
		return ""
	}
	return r.h.URL()
}

// tokenTemplatesInvalid is the missing capability for tokens whose
// secretTemplate is invalid, given as "<token>: <why>".
func tokenTemplatesInvalid(invalid []string) *missingCapability {
	return &missingCapability{reason: reasonSecretTemplateInvalid, message: "the secretTemplate of these tokens is invalid, " +
		"so they aren't created or rotated: " + strings.Join(invalid, "; ")}
}
