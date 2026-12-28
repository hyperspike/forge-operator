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
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

const (
	// gitdbRootName is the site admin gitdb-admin bootstrap makes, whose
	// token sets up Hagane's account and is then dropped.
	gitdbRootName = "forge-operator"
	// gitdbForgeOrg and gitdbForgeAccount are Hagane's service account in
	// gitdb, forge/hagane.
	gitdbForgeOrg     = "forge"
	gitdbForgeAccount = "hagane"
	// gitdbForgeTTL is the forge token's lifetime: gitdb's longest.
	gitdbForgeTTL = "8760h0m0s"
)

// gitdbBootstrapJob runs gitdb-admin bootstrap once, writing the new site
// admin's token, the last line it prints, as the container's termination
// message, which the operator reads from the pod. The token lives a day.
// gitdb-admin's image has a shell; the CLI that would make the rest of
// the calls isn't in any image, so the operator makes them itself.
func gitdbBootstrapJob(h *hyperv1.Hagane) batchv1.JobSpec {
	s := gitdbService{part: "migrator", login: gitdbMigratorRole}
	spec := gitdbAdminJob(h, s, []string{"-c",
		"set -eu; out=$(gitdb-admin bootstrap --name " + gitdbRootName + " --ttl 1d); " +
			"printf '%s' \"$out\" | tail -n 1 > /dev/termination-log"},
		[]string{"/bin/sh"}, 0)
	spec.Template.Spec.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageReadFile
	return spec
}

// bootstrapGitdb sets up Hagane's account in gitdb: it runs the bootstrap
// Job and keeps the site admin's token in <name>-gitdb-root, then, as that
// admin, makes the forge org, the hagane service account (act-as and site
// admin), trusts Hagane as an OIDC issuer for users' tokens, and writes the
// account's token and principal id to <name>-gitdb-forge. The root token's
// Secret is then deleted.
func (r *HaganeReconciler) bootstrapGitdb(ctx context.Context, h *hyperv1.Hagane) (ctrl.Result, error) {
	rootKey := client.ObjectKey{Name: gitdbName(h, "root"), Namespace: h.Namespace}
	root := &corev1.Secret{}
	err := r.Get(ctx, rootKey, root)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	if err != nil || len(root.Data[fieldToken]) == 0 {
		return r.runGitdbBootstrapJob(ctx, h)
	}
	ca, err := r.haganeCABundle(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	api := &gitdbAdmin{base: r.gitdbAdminURL(h), token: strings.TrimSpace(string(root.Data[fieldToken])), http: r.httpClient(ca)}
	steps := []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/v1/orgs", map[string]any{fieldName: gitdbForgeOrg}},
		{http.MethodPost, "/api/v1/orgs/" + gitdbForgeOrg + "/service-accounts", map[string]any{fieldName: gitdbForgeAccount}},
		{http.MethodPut, "/api/v1/orgs/" + gitdbForgeOrg + "/service-accounts/" + gitdbForgeAccount + "/act-as", map[string]any{"enabled": true}},
		{http.MethodPut, "/api/v1/orgs/" + gitdbForgeOrg + "/service-accounts/" + gitdbForgeAccount + "/site-admin", map[string]any{"enabled": true}},
		// The routers fetch Hagane's keys in the cluster, from its issuer
		// listener over TLS from the internal CA: the public URL tokens
		// carry may not resolve, or hairpin, from inside it.
		{http.MethodPost, "/api/v1/issuers", map[string]any{"kind": "oidc", "issuer": haganeURL(h), "audience": "gitdb",
			"org": "", "login": false, "auto_provision": false, "user_tokens": true,
			"jwks_url": haganeJWKSURL(h), "ca_pem": string(ca)}},
	}
	for _, s := range steps {
		if err := api.call(ctx, s.method, s.path, s.body, nil, true); err != nil {
			return r.gitdbBootstrapFailed(h, err)
		}
	}
	var tok struct {
		Token string `json:"token"`
	}
	if err := api.call(ctx, http.MethodPost, "/api/v1/tokens", map[string]any{"principal": gitdbForgeOrg + "/" + gitdbForgeAccount,
		"expires_in": gitdbForgeTTL, "description": "hagane " + h.Namespace + "/" + h.Name}, &tok, false); err != nil {
		return r.gitdbBootstrapFailed(h, err)
	}
	var who struct {
		Principal int64 `json:"principal"`
	}
	forge := &gitdbAdmin{base: api.base, token: tok.Token, http: api.http}
	if err := forge.call(ctx, http.MethodGet, "/api/v1/whoami", nil, &who, false); err != nil {
		return r.gitdbBootstrapFailed(h, err)
	}
	if _, err := r.keepSecret(ctx, h, gitdbName(h, "forge"), "gitdb", func(d map[string][]byte) error {
		d[fieldToken] = []byte(tok.Token)
		d["principal"] = []byte(strconv.FormatInt(who.Principal, 10))
		return nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	if err := client.IgnoreNotFound(r.Delete(ctx, root)); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Eventf(h, nil, corev1.EventTypeNormal, "GitdbBootstrapped", "Bootstrap",
		"gitdb's forge/hagane account is set up; its token is in %s", gitdbName(h, "forge"))
	r.mark(h, conditionGitdbReady, metav1.ConditionFalse, reasonProgressing,
		"Hagane's gitdb account is set up; the routers restart with Hagane as their authz provider")
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

func (r *HaganeReconciler) gitdbBootstrapFailed(h *hyperv1.Hagane, err error) (ctrl.Result, error) {
	r.mark(h, conditionGitdbReady, metav1.ConditionFalse, "BootstrapFailed", "setting up Hagane's gitdb account: "+err.Error())
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

// runGitdbBootstrapJob runs the bootstrap Job and, once it has finished,
// keeps the token from its pod's termination message in <name>-gitdb-root
// and deletes the Job and its pod, so the token is held only by the Secret.
func (r *HaganeReconciler) runGitdbBootstrapJob(ctx context.Context, h *hyperv1.Hagane) (ctrl.Result, error) {
	name := gitdbName(h, "bootstrap")
	state, err := r.runJob(ctx, h, name, "gitdb-admin", gitdbBootstrapJob(h))
	if err != nil {
		return ctrl.Result{}, err
	}
	switch state {
	case jobRunning:
		r.mark(h, conditionGitdbReady, metav1.ConditionFalse, reasonProgressing, "bootstrapping gitdb's site admin")
		return ctrl.Result{}, nil
	case jobFailed:
		r.mark(h, conditionGitdbReady, metav1.ConditionFalse, "BootstrapFailed",
			"gitdb-admin bootstrap failed"+r.jobStuckDetail(ctx, h, name)+": see the Job "+name+"'s log. It works only on a gitdb with no site admin yet")
		return ctrl.Result{}, nil
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(h.Namespace), client.MatchingLabels{"job-name": name}); err != nil {
		return ctrl.Result{}, err
	}
	token := ""
	for _, p := range pods.Items {
		for _, c := range p.Status.ContainerStatuses {
			if t := c.State.Terminated; t != nil && t.ExitCode == 0 && strings.TrimSpace(t.Message) != "" {
				token = strings.TrimSpace(t.Message)
			}
		}
	}
	if token == "" {
		r.mark(h, conditionGitdbReady, metav1.ConditionFalse, "BootstrapFailed",
			"the bootstrap Job "+name+" finished but its pod's token is gone; gitdb-admin bootstrap works only once, so make a site admin's token with gitdb-admin and put it in the Secret "+gitdbName(h, "root")+", key token")
		return ctrl.Result{}, nil
	}
	if _, err := r.keepSecret(ctx, h, gitdbName(h, "root"), "gitdb", func(d map[string][]byte) error {
		d[fieldToken] = []byte(token)
		return nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	if err := client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// haganeJWKSURL is where gitdb's routers fetch Hagane's keys: its issuer
// listener on the authz Service, whose certificate the internal CA signs.
func haganeJWKSURL(h *hyperv1.Hagane) string {
	return "https://" + haganeAuthz(h) + "." + h.Namespace + ".svc:" + strconv.Itoa(haganeIssuerPort) + "/.well-known/jwks.json"
}

// haganeCABundle is the internal CA's certificate.
func (r *HaganeReconciler) haganeCABundle(ctx context.Context, h *hyperv1.Hagane) ([]byte, error) {
	s := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: haganeCA(h), Namespace: h.Namespace}, s); err != nil {
		return nil, fmt.Errorf("the internal CA %s: %w", haganeCA(h), err)
	}
	ca := s.Data[caCertKey]
	if len(ca) == 0 {
		ca = s.Data["tls.crt"]
	}
	return ca, nil
}

func (r *HaganeReconciler) gitdbAdminURL(h *hyperv1.Hagane) string {
	if r.GitdbURL != nil {
		return r.GitdbURL(h)
	}
	return "https://" + gitdbName(h, "router") + "." + h.Namespace + ".svc"
}

func (r *HaganeReconciler) httpClient(ca []byte) *http.Client {
	if r.HTTP != nil {
		return r.HTTP(ca)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	return &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
}

// gitdbAdmin calls gitdb's admin API, as its CLI does.
type gitdbAdmin struct {
	base, token string
	http        *http.Client
}

var errGitdbConflict = errors.New("already exists")

// call makes one request; a 409 is success when conflictOK.
func (g *gitdbAdmin) call(ctx context.Context, method, path string, in, out any, conflictOK bool) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusConflict && conflictOK:
		return nil
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("%s %s: %w", method, path, errGitdbConflict)
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return nil
}
