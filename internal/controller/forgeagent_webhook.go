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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	g "code.gitea.io/sdk/gitea"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// forgeAgentWebhookPath is where a repository's webhook reports labelled
// issues for a ForgeAgent: <path>/<namespace>/<name>.
const forgeAgentWebhookPath = "/agents/"

func forgeAgentWebhookSecretName(agent *hyperv1.ForgeAgent) string {
	return agent.Name + "-webhook"
}

// serveAgent stamps the ForgeAgent a signed delivery names, which has it
// reconciled at once. The reconcile reads the repositories' labelled issues
// itself, so nothing in the delivery is used, and a lost one costs a
// minute.
func (s *RunnerWebhookServer) serveAgent(w http.ResponseWriter, req *http.Request) {
	logger := log.FromContext(req.Context()).WithName("agent-webhook")
	ns, name, ok := strings.Cut(strings.TrimPrefix(req.URL.Path, forgeAgentWebhookPath), "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		http.NotFound(w, req)
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, runnerWebhookMaxBody))
	if err != nil {
		http.Error(w, "reading the body", http.StatusBadRequest)
		return
	}
	key := types.NamespacedName{Namespace: ns, Name: name}
	agent := &hyperv1.ForgeAgent{}
	secret := &corev1.Secret{}
	if err := s.Reader.Get(req.Context(), key, agent); err != nil {
		http.NotFound(w, req)
		return
	}
	err = s.Reader.Get(req.Context(), types.NamespacedName{Namespace: ns, Name: forgeAgentWebhookSecretName(agent)}, secret)
	if err != nil || !validSignature(secret.Data[runnerWebhookSecretKey], body, req.Header.Get("X-Gitea-Signature")) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	patch := client.MergeFrom(agent.DeepCopy())
	if agent.Annotations == nil {
		agent.Annotations = map[string]string{}
	}
	agent.Annotations[forgeAgentIssueLabelledAnnotation] = time.Now().UTC().Format(time.RFC3339Nano)
	if err := s.Client.Patch(req.Context(), agent, patch); err != nil {
		logger.Error(err, "stamping a ForgeAgent with a labelled issue", "forgeagent", key)
		http.Error(w, "stamping the ForgeAgent", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (r *ForgeAgentReconciler) agentWebhookURL(agent *hyperv1.ForgeAgent) string {
	return strings.TrimSuffix(r.WebhookURL, "/") + forgeAgentWebhookPath + agent.Namespace + "/" + agent.Name
}

// ensureWebhookSecret keeps the secret the agent's repository webhooks are
// signed with, or removes it when the webhook server is off. fresh reports
// that it was just made, so existing webhooks have the wrong secret.
func (r *ForgeAgentReconciler) ensureWebhookSecret(ctx context.Context, agent *hyperv1.ForgeAgent) (string, bool, error) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: forgeAgentWebhookSecretName(agent), Namespace: agent.Namespace}}
	if r.WebhookURL == "" {
		err := r.Get(ctx, client.ObjectKeyFromObject(secret), secret)
		if err == nil && metav1.IsControlledBy(secret, agent) {
			return "", false, client.IgnoreNotFound(r.Delete(ctx, secret))
		}
		return "", false, client.IgnoreNotFound(err)
	}
	fresh := false
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		secret.Labels[forgeAgentLabel] = agent.Name
		if len(secret.Data[runnerWebhookSecretKey]) == 0 {
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				return err
			}
			secret.Data = map[string][]byte{runnerWebhookSecretKey: []byte(hex.EncodeToString(buf))}
			fresh = true
		}
		return controllerutil.SetControllerReference(agent, secret, r.Scheme)
	}); err != nil {
		return "", false, fmt.Errorf("webhook secret: %w", err)
	}
	return string(secret.Data[runnerWebhookSecretKey]), fresh, nil
}

// repoHook is a webhook as the forge lists it.
type repoHook struct {
	ID     int64             `json:"id"`
	Config map[string]string `json:"config"`
}

// syncRepoWebhook gives an admitted repository the webhook that reports its
// labelled issues, or removes it when the webhook server is off. Failing
// to is reported, not fatal: the poll still finds the issues.
func (r *ForgeAgentReconciler) syncRepoWebhook(ctx context.Context, agent *hyperv1.ForgeAgent, call forgeCaller,
	f forgeInfo, ar *agentRepo, secret string, fresh bool) {
	err := r.keepRepoWebhook(ctx, agent, call, f, ar, secret, fresh)
	if err != nil {
		log.FromContext(ctx).Error(err, "keeping a repository's agent webhook", "repository", ar.full())
		r.Recorder.Eventf(agent, nil, corev1.EventTypeWarning, "WebhookFailed", "Reconcile",
			"the webhook on %s for labelled issues: %v; its issues are still polled", ar.full(), err)
	}
}

func (r *ForgeAgentReconciler) keepRepoWebhook(ctx context.Context, agent *hyperv1.ForgeAgent, call forgeCaller,
	f forgeInfo, ar *agentRepo, secret string, fresh bool) error {
	if r.WebhookURL == "" {
		if ar.entry.WebhookID != 0 {
			if err := deleteRepoHook(ctx, call, ar.owner, ar.name, ar.entry.WebhookID); err != nil {
				return err
			}
			ar.entry.WebhookID = 0
		}
		return nil
	}
	if ar.entry.WebhookID != 0 && !fresh {
		return nil
	}
	url := r.agentWebhookURL(agent)
	// One left by an earlier attempt, or signed with a lost secret, is
	// replaced.
	var hooks []repoHook
	if _, err := call(ctx, http.MethodGet, fmt.Sprintf("%s/hooks?limit=%d", repoPath(ar.owner, ar.name), giteaPageSize), nil, &hooks); err != nil {
		return fmt.Errorf("listing %s's webhooks: %w", ar.full(), err)
	}
	for _, h := range hooks {
		if h.Config["url"] == url {
			if err := deleteRepoHook(ctx, call, ar.owner, ar.name, h.ID); err != nil {
				return err
			}
		}
	}
	hookType := g.HookTypeGitea
	if f.forgejo {
		hookType = g.HookType("forgejo")
	}
	var hook repoHook
	if _, err := call(ctx, http.MethodPost, repoPath(ar.owner, ar.name)+"/hooks", g.CreateHookOption{
		Type:   hookType,
		Active: true,
		Events: []string{"issue_label"},
		Config: map[string]string{"url": url, "content_type": "json", "secret": secret},
	}, &hook); err != nil {
		return fmt.Errorf("creating %s's webhook: %w", ar.full(), err)
	}
	ar.entry.WebhookID = hook.ID
	return nil
}

// deleteRepoHook deletes webhook id from owner/name; one already gone is
// fine.
func deleteRepoHook(ctx context.Context, call forgeCaller, owner, name string, id int64) error {
	status, err := call(ctx, http.MethodDelete, fmt.Sprintf("%s/hooks/%d", repoPath(owner, name), id), nil, nil)
	if err != nil && status != http.StatusNotFound {
		return fmt.Errorf("deleting %s/%s's webhook %d: %w", owner, name, id, err)
	}
	return nil
}
