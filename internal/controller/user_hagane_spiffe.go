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
	"net/http"
	"regexp"
	"slices"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// A bot User with spec.spiffe is bound to a SPIFFE ID (design §5).

const (
	spiffeRoleUser = "user"

	reasonSPIFFEIDTaken    = "SPIFFEIDTaken"
	reasonSPIFFEIDReserved = "SPIFFEIDReserved"
	reasonSPIFFERefused    = "SPIFFERefused"
)

// spiffeReservedID matches the IDs the operator keeps for itself, its
// scale sets and its sandboxes.
var spiffeReservedID = regexp.MustCompile(`^spiffe://[^/]+/forge-operator(/|$)`)

// spireServed is whether spire-controller-manager's CRD is installed.
func (r *UserReconciler) spireServed() bool {
	if r.SpireServed != nil {
		return *r.SpireServed
	}
	return kindServed(r.RESTMapper(), clusterSPIFFEIDGVK)
}

// userSpiffeID is the ID user's bot is bound to, or why there is none.
func userSpiffeID(user *hyperv1.User, h *hyperv1.Hagane) (string, string, string) {
	sp := user.Spec.Spiffe
	id := sp.ID
	if id == "" {
		if h.Spec.Spiffe == nil {
			return "", reasonHaganeNotSPIFFE, "the Hagane " + h.Name + " has no spec.spiffe, so spiffe needs an id"
		}
		id = "spiffe://" + h.Spec.Spiffe.TrustDomain + "/ns/" + user.Namespace + "/sa/" + sp.ServiceAccount.Name
	}
	if spiffeReservedID.MatchString(id) {
		return "", reasonSPIFFEIDReserved, id + " is under /forge-operator/, which is the operator's own"
	}
	return id, "", ""
}

// syncHaganeBotSpiffe binds the bot to its SPIFFE ID, registering its
// ServiceAccount, or unbinds it once spec.spiffe goes. It returns why it
// can't, when it can't.
func (r *UserReconciler) syncHaganeBotSpiffe(ctx context.Context, conn *haganeConn, user *hyperv1.User) (string, string, error) {
	sp, st := user.Spec.Spiffe, user.Status.Spiffe
	if sp == nil {
		if err := deleteClusterSPIFFEIDs(ctx, r.Client, user, r.spireServed(), spiffeRoleUser); err != nil {
			return "", "", err
		}
		if st == nil {
			return "", "", nil
		}
		if reason, msg, err := r.bindHaganeBot(ctx, conn, user.Name, "", nil); err != nil || reason != "" {
			return reason, msg, err
		}
		user.Status.Spiffe = nil
		return "", "", nil
	}
	id, reason, msg := userSpiffeID(user, conn.hagane)
	if reason != "" {
		return reason, msg, nil
	}
	// Bound first: Hagane binds one bot per ID, so once it is this bot's,
	// registering it gives the ServiceAccount's pods nobody else's.
	if st == nil || st.ID != id || !slices.Equal(st.Scopes, sp.Scopes) {
		if reason, msg, err := r.bindHaganeBot(ctx, conn, user.Name, id, sp.Scopes); err != nil || reason != "" {
			if err := deleteClusterSPIFFEIDs(ctx, r.Client, user, r.spireServed(), spiffeRoleUser); err != nil {
				return "", "", err
			}
			return reason, msg, err
		}
	}
	if hs := conn.hagane.Spec.Spiffe; sp.ServiceAccount != nil && hs != nil && hs.SpireControllerManager != nil {
		if !r.spireServed() {
			return reasonControllerManagerAbsent, "spire-controller-manager's ClusterSPIFFEID isn't installed", nil
		}
		w := OperatorWorkload{Namespace: user.Namespace, ServiceAccount: sp.ServiceAccount.Name}
		if err := upsertClusterSPIFFEID(ctx, r.Client, user, hs, spiffeRoleUser, id, w); err != nil {
			return "", "", err
		}
	} else if err := deleteClusterSPIFFEIDs(ctx, r.Client, user, r.spireServed(), spiffeRoleUser); err != nil {
		return "", "", err
	}
	user.Status.Spiffe = &hyperv1.UserSpiffeStatus{ID: id, Scopes: slices.Clone(sp.Scopes)}
	return "", "", nil
}

// bindHaganeBot binds enterprise bot login to id ("" unbinds it), its
// SVIDs narrowed to scopes.
func (r *UserReconciler) bindHaganeBot(ctx context.Context, conn *haganeConn, login, id string, scopes []string) (string, string, error) {
	if scopes == nil {
		scopes = []string{}
	}
	raw, _ := json.Marshal(map[string]any{"spiffe_id": id, "spiffe_scopes": scopes})
	u, err := conn.api.UpdateEnterpriseBotWithBodyWithResponse(ctx, conn.enterprise, login, "application/json", bytes.NewReader(raw))
	if err != nil {
		return "", "", err
	}
	switch u.StatusCode() {
	case http.StatusOK:
		return "", "", nil
	case http.StatusConflict:
		if problemCode(u.Body) == "spiffe_id_taken" {
			return reasonSPIFFEIDTaken, "another bot is bound to " + id, nil
		}
	}
	return reasonSPIFFERefused, haganeErr("binding the bot "+login+" to "+id, u, nil, http.StatusOK).Error(), nil
}
