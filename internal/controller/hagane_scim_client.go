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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// A small SCIM 2.0 client (RFC 7644) of the part of Hagane's SCIM service
// the User reconciler uses. SCIM isn't in Hagane's OpenAPI document, so
// it has no generated client.

const scimUserSchema = "urn:ietf:params:scim:schemas:core:2.0:User"

type scimEmail struct {
	Value   string `json:"value"`
	Primary bool   `json:"primary,omitempty"`
}

type scimUser struct {
	Schemas     []string          `json:"schemas"`
	ID          string            `json:"id,omitempty"`
	ExternalID  string            `json:"externalId"`
	UserName    string            `json:"userName"`
	Name        map[string]string `json:"name,omitempty"`
	DisplayName string            `json:"displayName,omitempty"`
	Emails      []scimEmail       `json:"emails,omitempty"`
	Active      bool              `json:"active"`
}

// matches is whether u already says what want does.
func (u *scimUser) matches(want scimUser) bool {
	email := func(es []scimEmail) string {
		for _, e := range es {
			if e.Primary || len(es) == 1 {
				return strings.ToLower(e.Value)
			}
		}
		return ""
	}
	return u.ExternalID == want.ExternalID && strings.EqualFold(u.UserName, want.UserName) &&
		u.DisplayName == want.DisplayName && u.Active == want.Active && email(u.Emails) == email(want.Emails)
}

// scimClient is the operator's SCIM client of one Hagane provider.
type scimClient struct {
	hagane, provider string
	base, token      string
	http             *http.Client
}

// scimFor is the SCIM client of the Hagane inst names, with the operator's
// SCIM token. With no error and no client, reason and message say what it
// waits for.
func scimFor(ctx context.Context, c client.Client, inst hyperv1.InstanceType, ns string) (*scimClient, string, string, error) {
	key := client.ObjectKey{Name: inst.Name, Namespace: inst.Namespace}
	if key.Namespace == "" {
		key.Namespace = ns
	}
	h := &hyperv1.Hagane{}
	if err := c.Get(ctx, key, h); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, reasonHaganeNotFound, "no Hagane " + key.String(), nil
		}
		return nil, "", "", err
	}
	if haganeScimProvider(h) == "" {
		return nil, reasonHaganeNotReady, "the Hagane " + key.String() +
			" has no identity provider to provision people through: set its spec.identityProviders", nil
	}
	sec := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKey{Name: haganeScimToken(h), Namespace: h.Namespace}, sec)
	if apierrors.IsNotFound(err) || (err == nil && len(sec.Data[fieldToken]) == 0) {
		return nil, reasonHaganeNotReady, "waiting for the Hagane " + key.String() + " to mint the operator's SCIM token", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	return &scimClient{hagane: h.Name, provider: string(sec.Data[fieldProvider]),
		base: strings.TrimRight(string(sec.Data[fieldURL]), "/"), token: strings.TrimSpace(string(sec.Data[fieldToken])),
		http: &http.Client{Timeout: 30 * time.Second}}, "", "", nil
}

// do sends a SCIM request and decodes its answer into out, unless it is
// one of the statuses in also, which are answered as they are.
func (s *scimClient) do(ctx context.Context, method, path string, in, out any, want ...int) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("User-Agent", "forge-operator")
	if in != nil {
		req.Header.Set("Content-Type", "application/scim+json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("SCIM %s %s: %w", method, path, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if !slices.Contains(want, resp.StatusCode) {
		return resp.StatusCode, fmt.Errorf("SCIM %s %s: Hagane answered %d: %s", method, path, resp.StatusCode, problemDetail(b))
	}
	if out != nil && len(b) > 0 && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, fmt.Errorf("SCIM %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// findUser is the person provisioned through the provider as externalID,
// or nil.
func (s *scimClient) findUser(ctx context.Context, externalID string) (*scimUser, error) {
	var list struct {
		Resources []scimUser `json:"Resources"`
	}
	filter := "externalId eq " + strconv.Quote(externalID)
	if _, err := s.do(ctx, http.MethodGet, "/Users?filter="+url.QueryEscape(filter), nil, &list, http.StatusOK); err != nil {
		return nil, err
	}
	if len(list.Resources) == 0 {
		return nil, nil
	}
	return &list.Resources[0], nil
}

// getUser is the person with SCIM id id, or nil once they are gone.
func (s *scimClient) getUser(ctx context.Context, id string) (*scimUser, error) {
	u := &scimUser{}
	code, err := s.do(ctx, http.MethodGet, "/Users/"+url.PathEscape(id), nil, u, http.StatusOK, http.StatusNotFound)
	if err != nil || code == http.StatusNotFound {
		return nil, err
	}
	return u, nil
}

func (s *scimClient) createUser(ctx context.Context, u scimUser) (*scimUser, error) {
	out := &scimUser{}
	_, err := s.do(ctx, http.MethodPost, "/Users", u, out, http.StatusCreated)
	return out, err
}

func (s *scimClient) replaceUser(ctx context.Context, id string, u scimUser) (*scimUser, error) {
	out := &scimUser{}
	_, err := s.do(ctx, http.MethodPut, "/Users/"+url.PathEscape(id), u, out, http.StatusOK)
	return out, err
}

// deleteUser deactivates the person.
func (s *scimClient) deleteUser(ctx context.Context, id string) error {
	_, err := s.do(ctx, http.MethodDelete, "/Users/"+url.PathEscape(id), nil, nil, http.StatusNoContent, http.StatusNotFound)
	return err
}
