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
	"net/http"
	"slices"
	"strings"
	"time"

	hapi "github.com/hyperspike/hagane/client"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// An OAuthApp on a Hagane is one of the enterprise's own OAuth apps, made
// by the operator's bot. Hagane generates its client_id, a UUID, so the
// OAuthApp is keyed on status.clientID; status.applicationID, Gitea's
// numeric id, stays 0. Unlike Gitea, Hagane updates an app without
// touching its secret, and regenerates the secret on its own call, so a
// change to the app keeps the secret and only a Secret that lost it
// regenerates it. confidential can't change once an app is made: a change
// to it deletes the app and makes it again, with a new client ID.

// haganeDiscoveryClient reads Hagane's OpenID Connect discovery document,
// which needs no credential.
var haganeDiscoveryClient = &http.Client{Timeout: 10 * time.Second}

// Where Hagane serves OpenID Connect, under its issuer, when its discovery
// document doesn't say.
const (
	haganeAuthorizePath = "/login/oauth/authorize"
	haganeTokenPath     = "/login/oauth/token" // #nosec G101 -- a URL path, not a credential
	haganeUserinfoPath  = "/login/oauth/userinfo"
)

// haganeOAuthApp is the app an OAuthApp asks for on a Hagane.
type haganeOAuthApp struct {
	name         string
	redirectURIs []string
	confidential bool
	trusted      bool
}

func haganeOAuthAppWant(app *hyperv1.OAuthApp) haganeOAuthApp {
	opt := oauthAppOptions(app)
	return haganeOAuthApp{name: opt.Name, redirectURIs: opt.RedirectURIs, confidential: opt.ConfidentialClient,
		trusted: opt.SkipSecondaryAuthorization}
}

// haganeSecretHolds reports whether secret holds the credentials of the
// app clientID: its client ID, and its secret when it is confidential.
func haganeSecretHolds(secret *corev1.Secret, clientID string, confidential bool) bool {
	if secret == nil || clientID == "" || string(secret.Data[oauthKeyClientID]) != clientID {
		return false
	}
	return !confidential || len(secret.Data[oauthKeyClientSecret]) > 0
}

// haganeClientID is the app the OAuthApp holds: the one its Secret names,
// which is written before the status and so trusted over it, or the
// status's.
func haganeClientID(app *hyperv1.OAuthApp, secret *corev1.Secret) string {
	if secret != nil {
		if id := string(secret.Data[oauthKeyClientID]); id != "" {
			return id
		}
	}
	return app.Status.ClientID
}

// reconcileAppOnHagane is reconcileApp for an OAuthApp on a Hagane.
func (r *OAuthAppReconciler) reconcileAppOnHagane(ctx context.Context, app *hyperv1.OAuthApp) (ctrl.Result, error) {
	deleting := app.GetDeletionTimestamp() != nil
	if !deleting && controllerutil.AddFinalizer(app, oauthAppFinalizer) {
		if err := r.Update(ctx, app); err != nil {
			return ctrl.Result{}, err
		}
	}
	conn, reason, msg, err := haganeFor(ctx, r.Client, app.Spec.Instance, app.Namespace)
	if err != nil {
		markReadyCondition(app, &app.Status.Conditions, err, "", "", "")
		return ctrl.Result{}, err
	}
	var secret *corev1.Secret
	if deleting || conn != nil {
		if secret, err = r.ownedSecret(ctx, app, oauthAppSecretName(app)); err != nil && !deleting {
			markReadyCondition(app, &app.Status.Conditions, err, "", "", "")
			return ctrl.Result{}, err
		}
	}
	if conn == nil {
		if deleting && (reason == reasonHaganeNotFound || haganeClientID(app, secret) == "") {
			// No Hagane, or no app made in it: nothing to delete.
			return ctrl.Result{}, r.removeFinalizer(ctx, app)
		}
		// The Hagane is watched: its creation, or its operator's
		// credential becoming ready, requeues the OAuthApp.
		markCondition(app, &app.Status.Conditions, conditionReady, metav1.ConditionFalse, reason, msg)
		return ctrl.Result{}, nil
	}

	if deleting {
		if !controllerutil.ContainsFinalizer(app, oauthAppFinalizer) {
			return ctrl.Result{}, nil
		}
		if id := haganeClientID(app, secret); id != "" {
			resp, err := conn.api.DeleteEnterpriseOAuthAppWithResponse(ctx, conn.enterprise, id)
			if err := haganeErr("deleting the OAuth app "+id, resp, err, http.StatusNoContent, http.StatusNotFound); err != nil {
				r.event(app, corev1.EventTypeWarning, "DeleteFailed", "Delete", "%s", err.Error())
				return ctrl.Result{}, err
			}
			log.FromContext(ctx).Info("deleted OAuth app", "oauthapp", app.Name, "clientID", id)
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, app)
	}

	err = r.syncHaganeApp(ctx, conn, app, secret)
	markReadyCondition(app, &app.Status.Conditions, err, metav1.ConditionTrue, reasonSynced,
		fmt.Sprintf("the application exists in the Hagane %s and its credentials are in Secret %s",
			conn.hagane.Name, app.Status.SecretName))
	return ctrl.Result{}, err
}

// syncHaganeApp makes the enterprise's app, or adopts or brings in line
// the one it has, and writes its credentials and Hagane's endpoints to the
// Secret.
func (r *OAuthAppReconciler) syncHaganeApp(ctx context.Context, conn *haganeConn, app *hyperv1.OAuthApp,
	secret *corev1.Secret) error {
	secretName := oauthAppSecretName(app)
	ep, err := haganeOIDCEndpoints(ctx, conn)
	if err != nil {
		return err
	}
	ca, err := haganePublicCA(ctx, r.Client, conn.hagane)
	if err != nil {
		return err
	}
	want := haganeOAuthAppWant(app)

	var have *hapi.OAuthApp
	if id := haganeClientID(app, secret); id != "" {
		got, err := conn.api.GetEnterpriseOAuthAppWithResponse(ctx, conn.enterprise, id)
		if err := haganeErr("reading the OAuth app "+id, got, err, http.StatusOK, http.StatusNotFound); err != nil {
			return err
		}
		// Gone from the Hagane: adopt one of its name or make it again.
		if got.StatusCode() == http.StatusOK {
			have = got.JSON200
		}
	}
	adopted := false
	if have == nil {
		if have, err = r.findHaganeApp(ctx, conn, want.name); err != nil {
			return err
		}
		if have != nil {
			adopted = true
			r.event(app, corev1.EventTypeNormal, "Adopted", "Adopt",
				"adopted the Hagane's OAuth app %s, %s, which has the OAuthApp's name", want.name, have.ClientId)
		}
	}
	if have != nil && have.Confidential != want.confidential {
		// Hagane can't change it: make the app again, with a new client ID.
		if err := r.dropCredentials(ctx, secret); err != nil {
			return err
		}
		resp, err := conn.api.DeleteEnterpriseOAuthAppWithResponse(ctx, conn.enterprise, have.ClientId)
		if err := haganeErr("deleting the OAuth app "+have.ClientId, resp, err, http.StatusNoContent,
			http.StatusNotFound); err != nil {
			return err
		}
		r.event(app, corev1.EventTypeNormal, "Recreated", "Delete",
			"deleted the OAuth app %s to make it again with confidential %t, which Hagane can't change",
			have.ClientId, want.confidential)
		app.Status.ClientID = ""
		have, adopted = nil, false
	}

	var clientID, clientSecret string
	if have == nil {
		made, err := r.createHaganeApp(ctx, conn, want)
		if err != nil {
			return err
		}
		clientID = made.ClientId
		if made.ClientSecret != nil {
			clientSecret = *made.ClientSecret
		}
		r.event(app, corev1.EventTypeNormal, "Created", "Create", "OAuth app %s created in the Hagane", want.name)
	} else {
		clientID = have.ClientId
		if err := r.updateHaganeApp(ctx, conn, app, have, want); err != nil {
			return err
		}
		if want.confidential && (adopted || !haganeSecretHolds(secret, clientID, true)) {
			// The secret is shown only when it is made: make another. The
			// Secret's is dropped first, so one that can't be written is
			// made again next time rather than left stale.
			if err := r.dropCredentials(ctx, secret); err != nil {
				return err
			}
			resp, err := conn.api.RegenerateEnterpriseOAuthAppSecretWithResponse(ctx, conn.enterprise, clientID)
			if err := haganeErr("regenerating the OAuth app "+clientID+"'s secret", resp, err, http.StatusOK); err != nil {
				return err
			}
			clientSecret = resp.JSON200.ClientSecret
			r.event(app, corev1.EventTypeNormal, "ClientSecretRegenerated", "Update",
				"OAuth app %s's client secret regenerated in the Hagane", want.name)
		} else if want.confidential {
			clientSecret = string(secret.Data[oauthKeyClientSecret])
		}
	}
	// Recorded before the Secret is written, so an app whose Secret can't
	// be written is found again rather than made twice.
	app.Status.ClientID = clientID

	data := map[string][]byte{
		oauthKeyClientID:  []byte(clientID),
		oauthKeyIssuer:    []byte(ep.Issuer),
		oauthKeyDiscovery: []byte(discoveryURL(ep.Issuer)),
		oauthKeyAuthorize: []byte(ep.AuthorizationEndpoint),
		oauthKeyToken:     []byte(ep.TokenEndpoint),
		oauthKeyUserinfo:  []byte(ep.UserinfoEndpoint),
	}
	if want.confidential {
		data[oauthKeyClientSecret] = []byte(clientSecret)
	}
	if len(ca) > 0 {
		data[oauthKeyCA] = ca
	}
	if err := r.writeSecret(ctx, app, secretName, 0, data); err != nil {
		return fmt.Errorf("writing secret %s: %w", secretName, err)
	}
	if old := app.Status.SecretName; old != "" && old != secretName {
		if err := r.deleteOwnedSecret(ctx, app, old); err != nil {
			return err
		}
	}
	app.Status.ApplicationID = 0
	app.Status.Issuer = ep.Issuer
	app.Status.SecretName = secretName
	return nil
}

// findHaganeApp is the enterprise's own app named name, nil when there is
// none. More than one is an error: which is the OAuthApp's is a person's
// call.
func (r *OAuthAppReconciler) findHaganeApp(ctx context.Context, conn *haganeConn, name string) (*hapi.OAuthApp, error) {
	var found []hapi.OAuthApp
	for cursor := (*string)(nil); ; {
		resp, err := conn.api.ListEnterpriseOAuthAppsWithResponse(ctx, conn.enterprise,
			&hapi.ListEnterpriseOAuthAppsParams{Cursor: cursor})
		if err := haganeErr("listing the enterprise's OAuth apps", resp, err, http.StatusOK); err != nil {
			return nil, err
		}
		for _, a := range resp.JSON200.Items {
			if a.Name == name && a.Org == nil {
				found = append(found, a)
			}
		}
		if cursor = resp.JSON200.NextCursor; cursor == nil || *cursor == "" {
			break
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	}
	ids := make([]string, 0, len(found))
	for _, a := range found {
		ids = append(ids, a.ClientId)
	}
	return nil, fmt.Errorf("the enterprise has %d OAuth apps named %q (%s); delete all but one to have the OAuthApp adopt it",
		len(found), name, strings.Join(ids, ", "))
}

func (r *OAuthAppReconciler) createHaganeApp(ctx context.Context, conn *haganeConn, want haganeOAuthApp) (*hapi.OAuthAppCreated, error) {
	resp, err := conn.api.CreateEnterpriseOAuthAppWithResponse(ctx, conn.enterprise, hapi.CreateOAuthApp{
		Name: want.name, RedirectUris: slices.Clone(want.redirectURIs),
		Confidential: new(want.confidential), Trusted: new(want.trusted)})
	if err := haganeErr("creating the OAuth app "+want.name, resp, err, http.StatusCreated); err != nil {
		return nil, err
	}
	made := resp.JSON201
	if made == nil || made.ClientId == "" || (want.confidential && (made.ClientSecret == nil || *made.ClientSecret == "")) {
		return nil, errors.New("creating the OAuth app " + want.name + ": Hagane returned no credentials")
	}
	return made, nil
}

// updateHaganeApp brings the app's name, redirect URIs and trust in line
// with want. Hagane keeps the secret.
func (r *OAuthAppReconciler) updateHaganeApp(ctx context.Context, conn *haganeConn, app *hyperv1.OAuthApp,
	have *hapi.OAuthApp, want haganeOAuthApp) error {
	if have.Name == want.name && sameSet(have.RedirectUris, want.redirectURIs) && have.Trusted == want.trusted {
		return nil
	}
	uris := slices.Clone(want.redirectURIs)
	resp, err := conn.api.UpdateEnterpriseOAuthAppWithResponse(ctx, conn.enterprise, have.ClientId, hapi.UpdateOAuthApp{
		Name: new(want.name), RedirectUris: &uris, Trusted: new(want.trusted)})
	if err := haganeErr("updating the OAuth app "+have.ClientId, resp, err, http.StatusOK); err != nil {
		return err
	}
	r.event(app, corev1.EventTypeNormal, "Updated", "Update", "OAuth app %s updated in the Hagane", want.name)
	return nil
}

// haganeOIDCEndpoints are the Hagane's OpenID Connect issuer and
// endpoints: from its discovery document, when the operator reaches it and
// it lists them, and otherwise under its external URL, the issuer.
func haganeOIDCEndpoints(ctx context.Context, conn *haganeConn) (*oidcEndpoints, error) {
	issuer := haganeURL(conn.hagane)
	if issuer == "" {
		return nil, fmt.Errorf("the Hagane %s has no spec.ingress or spec.gateway host, so no issuer for its OAuth apps",
			conn.hagane.Name)
	}
	root := strings.TrimSuffix(strings.TrimSuffix(conn.base, "/"), "/api/v1")
	ep := &oidcEndpoints{}
	_, err := doJSON(ctx, haganeDiscoveryClient.Do, root, http.MethodGet, "/.well-known/openid-configuration", nil, ep)
	if err == nil && ep.Issuer != "" && ep.AuthorizationEndpoint != "" && ep.TokenEndpoint != "" && ep.UserinfoEndpoint != "" {
		return ep, nil
	}
	log.FromContext(ctx).V(1).Info("deriving the Hagane's OpenID Connect endpoints from its issuer",
		"issuer", issuer, "discoveryError", err)
	return &oidcEndpoints{Issuer: issuer, AuthorizationEndpoint: issuer + haganeAuthorizePath,
		TokenEndpoint: issuer + haganeTokenPath, UserinfoEndpoint: issuer + haganeUserinfoPath}, nil
}

// haganePublicCA is the ca.crt cert-manager wrote with the public
// Certificate the operator requested for the Hagane through
// spec.ingress.certificate or spec.gateway.certificate, nil when it
// requested none or the issuer, such as ACME, wrote no ca.crt.
// spec.trustCA is what Hagane trusts of others, not what signs it, so it
// isn't used.
func haganePublicCA(ctx context.Context, c client.Client, h *hyperv1.Hagane) ([]byte, error) {
	var cert *hyperv1.CertificateIssuerSpec
	switch {
	case h.Spec.Ingress != nil:
		cert = h.Spec.Ingress.Certificate
	case h.Spec.Gateway != nil:
		cert = h.Spec.Gateway.Certificate
	}
	if haganePublicCertSpec(h, cert) == nil {
		return nil, nil
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: haganePublicCert(h), Namespace: h.Namespace}, secret); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return secret.Data[caCertKey], nil
}
