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

	"github.com/google/uuid"
	hapi "github.com/hyperspike/hagane/client"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Webhooks on a Hagane: an org's or a repo's, from the same spec as a
// Gitea's. Hagane delivers in Gitea's format (format gitea), so a
// receiver written for Gitea keeps working; its events have Hagane's names,
// which haganeEvents maps Gitea's onto.

// haganeHooks is an org's or a repo's webhooks.
type haganeHooks struct {
	list   func(ctx context.Context, cursor *string) ([]hapi.Webhook, *string, error)
	create func(ctx context.Context, b hapi.CreateWebhook) (hapi.Webhook, error)
	update func(ctx context.Context, id uuid.UUID, b hapi.UpdateWebhook) error
	delete func(ctx context.Context, id uuid.UUID) error
}

func orgHaganeHooks(api *hapi.ClientWithResponses, org string) haganeHooks {
	return haganeHooks{
		list: func(ctx context.Context, cursor *string) ([]hapi.Webhook, *string, error) {
			r, err := api.ListOrgWebhooksWithResponse(ctx, org, &hapi.ListOrgWebhooksParams{Cursor: cursor})
			if err := haganeErr("listing "+org+"'s webhooks", r, err, http.StatusOK); err != nil {
				return nil, nil, err
			}
			return r.JSON200.Items, r.JSON200.NextCursor, nil
		},
		create: func(ctx context.Context, b hapi.CreateWebhook) (hapi.Webhook, error) {
			r, err := api.CreateOrgWebhookWithResponse(ctx, org, b)
			if err := haganeErr("creating a webhook of "+org, r, err, http.StatusCreated); err != nil {
				return hapi.Webhook{}, err
			}
			return *r.JSON201, nil
		},
		update: func(ctx context.Context, id uuid.UUID, b hapi.UpdateWebhook) error {
			r, err := api.UpdateOrgWebhookWithResponse(ctx, org, id, b)
			return haganeErr("updating a webhook of "+org, r, err, http.StatusOK)
		},
		delete: func(ctx context.Context, id uuid.UUID) error {
			r, err := api.DeleteOrgWebhookWithResponse(ctx, org, id)
			return haganeErr("deleting a webhook of "+org, r, err, http.StatusNoContent, http.StatusNotFound)
		},
	}
}

func repoHaganeHooks(api *hapi.ClientWithResponses, owner, repo string) haganeHooks {
	full := owner + "/" + repo
	return haganeHooks{
		list: func(ctx context.Context, cursor *string) ([]hapi.Webhook, *string, error) {
			r, err := api.ListRepoWebhooksWithResponse(ctx, owner, repo, &hapi.ListRepoWebhooksParams{Cursor: cursor})
			if err := haganeErr("listing "+full+"'s webhooks", r, err, http.StatusOK); err != nil {
				return nil, nil, err
			}
			return r.JSON200.Items, r.JSON200.NextCursor, nil
		},
		create: func(ctx context.Context, b hapi.CreateWebhook) (hapi.Webhook, error) {
			r, err := api.CreateRepoWebhookWithResponse(ctx, owner, repo, b)
			if err := haganeErr("creating a webhook of "+full, r, err, http.StatusCreated); err != nil {
				return hapi.Webhook{}, err
			}
			return *r.JSON201, nil
		},
		update: func(ctx context.Context, id uuid.UUID, b hapi.UpdateWebhook) error {
			r, err := api.UpdateRepoWebhookWithResponse(ctx, owner, repo, id, b)
			return haganeErr("updating a webhook of "+full, r, err, http.StatusOK)
		},
		delete: func(ctx context.Context, id uuid.UUID) error {
			r, err := api.DeleteRepoWebhookWithResponse(ctx, owner, repo, id)
			return haganeErr("deleting a webhook of "+full, r, err, http.StatusNoContent, http.StatusNotFound)
		},
	}
}

// haganeEvents maps a Gitea webhook's events onto Hagane's.
func haganeEvents(events []string) ([]string, error) {
	var out []string
	add := func(e ...string) {
		for _, x := range e {
			if !slices.Contains(out, x) {
				out = append(out, x)
			}
		}
	}
	for _, e := range events {
		switch {
		case e == "push":
			add("push.*")
		case e == "create":
			add("branch.created", "push.created")
		case e == "delete":
			add("branch.deleted", "push.deleted")
		case e == "issues", e == "issue_assign", e == "issue_label", e == "issue_milestone":
			add("issue.*")
		case e == "issue_comment":
			add("issue_comment.*")
		case e == "pull_request_comment":
			add("pull_request_comment.*")
		case strings.HasPrefix(e, "pull_request_review"):
			add("pull_request_review.*")
		case strings.HasPrefix(e, "pull_request"):
			add("pull_request.*")
		case e == "release":
			add("release.*")
		case e == "repository":
			add("repository.*")
		default:
			return nil, fmt.Errorf("no event of Hagane's is like Gitea's %q", e)
		}
	}
	return out, nil
}

// haganeHookFormat is the delivery format for a spec's type.
func haganeHookFormat(w *webhook) (hapi.WebhookFormat, error) {
	switch w.hookType() {
	case Gitea, "forgejo", "gogs":
		return hapi.WebhookGitea, nil
	case "slack", "mattermost":
		return hapi.WebhookSlack, nil
	}
	return "", fmt.Errorf("%s webhooks aren't a format Hagane delivers: use gitea or slack", w.hookType())
}

// syncHaganeWebhooks makes target's operator-made webhooks match spec,
// recording them in status by URL.
func syncHaganeWebhooks(ctx context.Context, c client.Reader, ns string, target haganeHooks,
	spec []hyperv1.Webhook, status *[]hyperv1.WebhookStatus) error {
	if len(spec) == 0 && len(*status) == 0 {
		return nil
	}
	var hooks []hapi.Webhook
	for cursor := (*string)(nil); ; {
		page, next, err := target.list(ctx, cursor)
		if err != nil {
			return err
		}
		hooks = append(hooks, page...)
		if next == nil || *next == "" {
			break
		}
		cursor = next
	}
	byID := map[string]hapi.Webhook{}
	for _, h := range hooks {
		byID[h.Id.String()] = h
	}
	var errs []error
	for _, s := range spec {
		w := &webhook{Webhook: s}
		if s.SecretRef != nil {
			var err error
			if w.secret, w.secretSource, err = secretValue(ctx, c, ns, *s.SecretRef); err != nil {
				errs = append(errs, fmt.Errorf("webhook %s: %w", s.URL, err))
				continue
			}
		}
		i := slices.IndexFunc(*status, func(x hyperv1.WebhookStatus) bool { return x.URL == s.URL })
		st := hyperv1.WebhookStatus{URL: s.URL}
		if i >= 0 {
			st = (*status)[i]
		}
		if err := syncHaganeWebhook(ctx, target, w, &st, byID); err != nil {
			errs = append(errs, fmt.Errorf("webhook %s: %w", s.URL, err))
		}
		if st.HaganeID == "" {
			continue
		}
		if i >= 0 {
			(*status)[i] = st
		} else {
			*status = append(*status, st)
		}
	}
	*status = slices.DeleteFunc(*status, func(x hyperv1.WebhookStatus) bool {
		if slices.ContainsFunc(spec, func(s hyperv1.Webhook) bool { return s.URL == x.URL }) {
			return false
		}
		if id, err := uuid.Parse(x.HaganeID); err == nil {
			if err := target.delete(ctx, id); err != nil {
				errs = append(errs, err)
				return false
			}
		}
		return true
	})
	if len(*status) == 0 {
		*status = nil
	}
	return errors.Join(errs...)
}

// syncHaganeWebhook creates, edits or replaces one hook. Hagane can't be
// given a new secret on an edit, so a changed secret replaces the hook.
func syncHaganeWebhook(ctx context.Context, target haganeHooks, w *webhook, st *hyperv1.WebhookStatus,
	byID map[string]hapi.Webhook) error {
	if w.BranchFilter != "" {
		return errors.New("a branch filter isn't something Hagane's webhooks have")
	}
	if w.contentType() != "json" {
		return errors.New("only JSON is what Hagane delivers")
	}
	format, err := haganeHookFormat(w)
	if err != nil {
		return err
	}
	events, err := haganeEvents(w.events())
	if err != nil {
		return err
	}
	existing, ok := byID[st.HaganeID]
	if ok && secretChanged(st.Applied, w.secretSource) {
		id := existing.Id
		if err := target.delete(ctx, id); err != nil {
			return err
		}
		ok = false
	}
	if !ok {
		b := hapi.CreateWebhook{Url: w.URL, Events: events, Format: &format, Active: new(w.active())}
		if w.secret != "" {
			b.Secret = new(w.secret)
		}
		h, err := target.create(ctx, b)
		if err != nil {
			return err
		}
		st.HaganeID, st.ID, st.Applied = h.Id.String(), 0, w.applied()
		return nil
	}
	if st.Applied == w.applied() && existing.Url == w.URL && existing.Active == w.active() && existing.Format == format {
		return nil
	}
	if err := target.update(ctx, existing.Id, hapi.UpdateWebhook{Url: new(w.URL), Events: &events, Format: &format,
		Active: new(w.active())}); err != nil {
		return err
	}
	st.Applied = w.applied()
	return nil
}
