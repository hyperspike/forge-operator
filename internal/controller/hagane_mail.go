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
	"net"
	"net/url"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Mail: spec.smtp, Forge's SMTPSpec, becomes HAGANE_SMTP_URL, which holds
// the login, so the operator writes it to a Secret of its own from the
// spec's Secrets, and HAGANE_EMAIL_FROM.

const (
	conditionMailReady = "MailReady"
	smtpURLKey         = "url"
)

func haganeSMTP(h *hyperv1.Hagane) string { return h.Name + "-smtp" }

// haganeSMTPURL is spec.smtp as Hagane's URL: smtps:// for implicit TLS,
// smtp:// for STARTTLS (Hagane's default), and smtp://…?tls=off in the
// clear.
func haganeSMTPURL(spec *hyperv1.SMTPSpec, user, password string) string {
	u := url.URL{Scheme: "smtp", Host: net.JoinHostPort(spec.Host, strconv.Itoa(int(smtpPort(spec))))}
	switch smtpProtocol(spec) {
	case "smtps":
		u.Scheme = "smtps"
	case "smtp":
		u.RawQuery = "tls=off"
	}
	switch {
	case user != "" && password != "":
		u.User = url.UserPassword(user, password)
	case user != "":
		u.User = url.User(user)
	}
	return u.String()
}

// haganeMailEnv is the mail settings for serve.
func haganeMailEnv(h *hyperv1.Hagane) []corev1.EnvVar {
	if h.Spec.SMTP == nil {
		return nil
	}
	smtpURL := secretEnv("HAGANE_SMTP_URL", haganeSMTP(h), smtpURLKey)
	// Optional: until the spec's Secrets are there, Hagane runs without mail.
	smtpURL.ValueFrom.SecretKeyRef.Optional = new(true)
	return []corev1.EnvVar{smtpURL, {Name: "HAGANE_EMAIL_FROM", Value: h.Spec.SMTP.From}}
}

// haganeMailSecrets are the spec's Secrets the mail URL is made from.
func haganeMailSecrets(h *hyperv1.Hagane) []string {
	var out []string
	if s := h.Spec.SMTP; s != nil {
		for _, ref := range []*corev1.SecretKeySelector{s.User, s.Password} {
			if ref != nil {
				out = append(out, ref.Name)
			}
		}
	}
	return out
}

// secretKey reads key of the Secret ref names; ok is false when either is
// missing.
func (r *HaganeReconciler) secretKey(ctx context.Context, h *hyperv1.Hagane, ref *corev1.SecretKeySelector) (string, bool, error) {
	if ref == nil {
		return "", true, nil
	}
	s := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: h.Namespace}, s); err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	v, ok := s.Data[ref.Key]
	return string(v), ok, nil
}

// upsertHaganeMail keeps <name>-smtp from spec.smtp, or deletes it.
func (r *HaganeReconciler) upsertHaganeMail(ctx context.Context, h *hyperv1.Hagane) error {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeSMTP(h), Namespace: h.Namespace}}
	spec := h.Spec.SMTP
	if spec == nil {
		meta.RemoveStatusCondition(&h.Status.Conditions, conditionMailReady)
		return r.deleteHaganeOwned(ctx, h, sec)
	}
	user, okUser, err := r.secretKey(ctx, h, spec.User)
	if err != nil {
		return err
	}
	password, okPassword, err := r.secretKey(ctx, h, spec.Password)
	if err != nil {
		return err
	}
	if !okUser || !okPassword {
		r.mark(h, conditionMailReady, metav1.ConditionFalse, "SecretMissing",
			"waiting for the Secrets of spec.smtp.user and spec.smtp.password; until then Hagane mails nothing")
		return r.deleteHaganeOwned(ctx, h, sec)
	}
	if _, err := r.keepSecret(ctx, h, haganeSMTP(h), haganeApp, func(data map[string][]byte) error {
		data[smtpURLKey] = []byte(haganeSMTPURL(spec, user, password))
		return nil
	}); err != nil {
		return err
	}
	r.mark(h, conditionMailReady, metav1.ConditionTrue, reasonSynced, "mail goes through "+spec.Host+" from "+spec.From)
	return nil
}
