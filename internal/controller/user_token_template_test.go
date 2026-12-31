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
	"maps"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Values the secretTemplate tests share.
const (
	argoSecretType = "argocd.argoproj.io/secret-type"
	argoRepository = "repository"
	argoUser       = "argo"
	argoTokenName  = "repo"
	tplTypeKey     = "type"
	tplGit         = "git"
	tplSecret      = "tpl-s3cret"
	tplToken       = "{{ .Token }}"
)

func TestCheckTokenTemplate(t *testing.T) {
	tok := func(tpl hyperv1.AccessTokenSecretTemplate) *hyperv1.AccessToken {
		return &hyperv1.AccessToken{Name: argoTokenName, SecretTemplate: &tpl}
	}
	tests := []struct {
		name string
		tok  *hyperv1.AccessToken
		url  string
		want string // a substring of the error; empty for none
	}{
		{name: "no template", tok: &hyperv1.AccessToken{Name: argoTokenName}},
		{name: "an Argo CD repository Secret", url: faForgeURL, tok: tok(hyperv1.AccessTokenSecretTemplate{
			Labels: map[string]string{argoSecretType: argoRepository},
			Data:   map[string]string{tplTypeKey: tplGit, fieldURL: "{{ .URL }}/infra/infra.git", PASSWORD: tplToken},
		})},
		{name: "a reserved data key", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Data: map[string]string{USERNAME: "{{ .Username }}"}}), want: `data key "username" is the operator's`},
		{name: "built-in functions", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Data: map[string]string{"auth": `{{ printf "%s:%s" .Username .Token }}`}})},
		{name: "a missing key", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Data: map[string]string{PASSWORD: "{{ .Password }}"}}), want: `map has no entry for key "Password"`},
		{name: "no sprig", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Data: map[string]string{PASSWORD: "{{ .Token | b64enc }}"}}), want: `function "b64enc" not defined`},
		{name: "a template that doesn't parse", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Data: map[string]string{PASSWORD: "{{ .Token "}}), want: `data key "password"`},
		{name: "the URL when the forge has none", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Data: map[string]string{fieldURL: "{{ .URL }}"}}), want: "external address isn't known"},
		{name: "a reserved label", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Labels: map[string]string{appInstanceLabel: "x"}}), want: "is the operator's"},
		{name: "a bad label value", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Labels: map[string]string{"a": strings.Repeat("x", 64)}}), want: `label "a"`},
		{name: "a reserved annotation", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Annotations: map[string]string{tokenIDAnnotation: "1"}}), want: "is the operator's"},
		{name: "a bad data key", tok: tok(hyperv1.AccessTokenSecretTemplate{
			Data: map[string]string{"a/b": "x"}}), want: `data key "a/b"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkTokenTemplate(tt.tok, tt.url)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("checkTokenTemplate = %v, want no error", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("checkTokenTemplate = %v, want an error with %q", err, tt.want)
			}
		})
	}
}

func TestApplyTokenSecret(t *testing.T) {
	user := &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: argoUser}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Labels:      map[string]string{appInstanceLabel: argoUser, "owner": "infra"},
		Annotations: map[string]string{tokenIDAnnotation: "7", "note": "theirs"},
	}}
	tok := &hyperv1.AccessToken{Name: argoTokenName, SecretTemplate: &hyperv1.AccessTokenSecretTemplate{
		Labels:      map[string]string{argoSecretType: argoRepository},
		Annotations: map[string]string{"a": "1", "b": "2"},
		Data:        map[string]string{PASSWORD: tplToken, fieldURL: "{{ .URL }}/x.git"},
	}}
	v := tokenValues{token: tplSecret, username: argoUser, url: faForgeURL}
	if err := applyTokenSecret(secret, user, tok, v); err != nil {
		t.Fatal(err)
	}
	wantData := map[string]string{fieldToken: tplSecret, USERNAME: argoUser, PASSWORD: tplSecret, fieldURL: faForgeURL + "/x.git"}
	if got := stringData(secret.Data); !maps.Equal(got, wantData) {
		t.Errorf("data = %v, want %v", got, wantData)
	}
	if secret.Labels[argoSecretType] != argoRepository || secret.Annotations["a"] != "1" {
		t.Errorf("template labels or annotations missing: %v %v", secret.Labels, secret.Annotations)
	}

	// A narrower template drops what the last one set, and nothing else.
	tok.SecretTemplate = &hyperv1.AccessTokenSecretTemplate{Annotations: map[string]string{"b": "3"}}
	if err := applyTokenSecret(secret, user, tok, v); err != nil {
		t.Fatal(err)
	}
	wantLabels := map[string]string{appInstanceLabel: argoUser, "owner": "infra"}
	if !maps.Equal(secret.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", secret.Labels, wantLabels)
	}
	wantAnnotations := map[string]string{tokenIDAnnotation: "7", "note": "theirs", "b": "3",
		tokenTemplateAnnotationsAnnotation: "b"}
	if !maps.Equal(secret.Annotations, wantAnnotations) {
		t.Errorf("annotations = %v, want %v", secret.Annotations, wantAnnotations)
	}
	if got := stringData(secret.Data); !maps.Equal(got, map[string]string{fieldToken: tplSecret, USERNAME: argoUser}) {
		t.Errorf("data = %v, want only token and username", got)
	}
}
