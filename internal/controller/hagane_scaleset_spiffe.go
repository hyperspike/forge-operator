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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	hapi "github.com/hyperspike/hagane/client"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/internal/hagane"
)

// A scale set with spec.spiffe authenticates with a JWT-SVID from the
// operator's Workload API (design §4): one SPIFFE ID, and with haganeRef
// one bot, per scale set, its SVIDs narrowed to org:runners.

const (
	spiffeRoleScaleSet = "scaleset"

	reasonHaganeNotSPIFFE  = "HaganeNotSPIFFE"
	reasonSVIDUnavailable  = "SVIDUnavailable"
	reasonScalerBotRefused = "ScalerBotRefused"
	reasonSPIFFEIDRefused  = "SPIFFEIDRefused"
)

// scaleSetIDRefused is why s may not use id, or "": an ID under
// /forge-operator/ other than its own namespace's scale set IDs (the
// operator's own, and sandboxes'), any Hagane's operator ID, and, when
// the operator registers it, anything outside its namespace's scale set
// IDs. Otherwise a scale set could have the operator call Hagane as
// another workload.
func (r *HaganeRunnerScaleSetReconciler) scaleSetIDRefused(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	ident scaleSetIdentity, registering bool) (string, error) {
	own := "/forge-operator/scaleset/" + s.Namespace + "/"
	_, path, _ := strings.Cut(strings.TrimPrefix(ident.id, "spiffe://"), "/")
	path = "/" + path
	switch {
	case spiffeReservedID.MatchString(ident.id) && !strings.HasPrefix(path, own):
		return ident.id + " is the operator's own, or a sandbox's: a scale set's ID under /forge-operator/ is under " + own, nil
	case registering && !strings.HasPrefix(ident.id, "spiffe://"+ident.hagane.Spec.Spiffe.TrustDomain+own):
		return "the operator registers only IDs under spiffe://" + ident.hagane.Spec.Spiffe.TrustDomain + own +
			" for a scale set; leave spiffe.id empty", nil
	}
	list := &hyperv1.HaganeList{}
	if err := r.List(ctx, list); err != nil {
		return "", err
	}
	for _, h := range list.Items {
		if st := h.Status.Spiffe; st != nil && st.OperatorID == ident.id {
			return ident.id + " is the operator's own ID on the Hagane " + h.Namespace + "/" + h.Name, nil
		}
	}
	return "", nil
}

// scaleSetIdentity is who a scale set with spec.spiffe is to Hagane.
type scaleSetIdentity struct {
	id, audience string
	// hagane is the haganeRef's Hagane, nil without one.
	hagane *hyperv1.Hagane
}

// scaleSetSpiffe works out s's SPIFFE ID and audience, or why it can't yet.
func (r *HaganeRunnerScaleSetReconciler) scaleSetSpiffe(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) (
	scaleSetIdentity, *agentBlocked, error) {
	sp := s.Spec.Spiffe
	ident := scaleSetIdentity{id: sp.ID, audience: sp.Audience}
	if ref := s.Spec.HaganeRef; ref != nil {
		h := &hyperv1.Hagane{}
		err := r.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: ref.Name}, h)
		if apierrors.IsNotFound(err) {
			return ident, &agentBlocked{reasonHaganeNotSPIFFE, "the Hagane " + ref.Name + " named by haganeRef doesn't exist"}, nil
		}
		if err != nil {
			return ident, nil, err
		}
		if h.Spec.Spiffe == nil || h.Status.Spiffe == nil || h.Status.Spiffe.TrustDomain == "" {
			return ident, &agentBlocked{reasonHaganeNotSPIFFE,
				"the Hagane " + ref.Name + " doesn't trust a SPIFFE trust domain yet; see its SPIFFEReady condition"}, nil
		}
		ident.hagane = h
		if ident.id == "" {
			ident.id = "spiffe://" + h.Spec.Spiffe.TrustDomain + "/forge-operator/scaleset/" + s.Namespace + "/" + s.Name
		}
		if ident.audience == "" {
			ident.audience = h.Status.Spiffe.Audience
		}
	}
	if ident.audience == "" {
		u, err := url.Parse(s.Spec.URL)
		if err != nil {
			return ident, nil, fmt.Errorf("url: %w", err)
		}
		ident.audience = u.Scheme + "://" + u.Host
	}
	if operatorSVIDs == nil {
		return ident, &agentBlocked{reasonNoWorkloadAPI,
			"the operator has no SPIFFE Workload API (SPIFFE_ENDPOINT_SOCKET); deploy it with config/spiffe"}, nil
	}
	return ident, nil, nil
}

// scalerBotLogin is the bot the operator makes for s: unique per scale
// set, within a login's 100 characters.
func scalerBotLogin(s *hyperv1.HaganeRunnerScaleSet) string {
	login := "scaler-" + s.Namespace + "-" + s.Name
	if len(login) <= 100 {
		return login
	}
	return login[:89] + "-" + shortHash([]byte(s.Namespace + "/" + s.Name))[:10]
}

// scalerScopes are the scopes the scaler bot's SVIDs are narrowed to.
func scalerScopes(s *hyperv1.HaganeRunnerScaleSet) []string {
	if s.Spec.Repository != "" {
		return []string{"repo:runners"}
	}
	return []string{"org:runners"}
}

// reconcileScaleSetSpiffe readies s's SVID: its registration, its bot,
// and an SVID from the Workload API. It returns the client to use, or why
// there is none yet.
func (r *HaganeRunnerScaleSetReconciler) reconcileScaleSetSpiffe(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	ca []byte) (*hagane.Client, *agentBlocked, error) {
	ident, blocked, err := r.scaleSetSpiffe(ctx, s)
	if err != nil || blocked != nil {
		return nil, blocked, err
	}
	registering := ident.hagane != nil && ident.hagane.Spec.Spiffe.SpireControllerManager != nil
	if why, err := r.scaleSetIDRefused(ctx, s, ident, registering); err != nil || why != "" {
		if why != "" {
			return nil, &agentBlocked{reasonSPIFFEIDRefused, why}, nil
		}
		return nil, nil, err
	}
	if h := ident.hagane; registering {
		if !r.spireServed() {
			return nil, &agentBlocked{reasonControllerManagerAbsent,
				"spire-controller-manager's ClusterSPIFFEID isn't installed"}, nil
		}
		if err := upsertClusterSPIFFEID(ctx, r.Client, s, h.Spec.Spiffe, spiffeRoleScaleSet, ident.id, operatorWorkload); err != nil {
			return nil, nil, fmt.Errorf("ClusterSPIFFEID: %w", err)
		}
	}
	// Only an ID the operator's pod holds: a scale set can't bind its bot
	// to some other workload's ID.
	if _, err := operatorSVIDs.JWT(ctx, ident.id, ident.audience); err != nil {
		return nil, &agentBlocked{reasonSVIDUnavailable,
			fmt.Sprintf("the operator's Workload API gives no SVID for %s yet: %v", ident.id, err)}, nil
	}
	if ident.hagane != nil {
		if blocked, err := r.ensureScalerBot(ctx, s, ident); err != nil || blocked != nil {
			return nil, blocked, err
		}
	}
	id, aud := ident.id, ident.audience
	hc, err := hagane.NewWithAuth(s.Spec.URL, func(ctx context.Context) (string, error) {
		return operatorSVIDs.JWT(ctx, id, aud)
	}, ca)
	if err != nil {
		return nil, nil, err
	}
	s.Status.Credential = hyperv1.HaganeCredentialSPIFFE
	s.Status.SpiffeID = id
	s.Status.CredentialExpiresAt, s.Status.CredentialRotatedAt = nil, nil
	apimeta.RemoveStatusCondition(&s.Status.Conditions, conditionCredentialRotated)
	if err := r.deleteHaganeRotationJob(ctx, s); err != nil {
		return nil, nil, err
	}
	return hc, nil, nil
}

// ensureScalerBot makes s's bot in its org, if it hasn't, bound to the
// scale set's ID: an owner of the org, its SVIDs narrowed to its runners.
func (r *HaganeRunnerScaleSetReconciler) ensureScalerBot(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	ident scaleSetIdentity) (*agentBlocked, error) {
	login := scalerBotLogin(s)
	if s.Status.ScalerBot == login && s.Status.SpiffeID == ident.id {
		return nil, nil
	}
	conn, reason, msg, err := haganeConnFor(ctx, r.Client, ident.hagane)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return &agentBlocked{reason, msg}, nil
	}
	org := s.Spec.Org
	body := map[string]any{"spiffe_id": ident.id, "spiffe_scopes": scalerScopes(s)}
	raw, _ := json.Marshal(body)
	g, err := conn.api.GetBotWithResponse(ctx, org, login)
	if err != nil {
		return nil, fmt.Errorf("the scaler bot: %w", err)
	}
	switch g.StatusCode() {
	case http.StatusNotFound:
		body[fieldLogin] = login
		body["display_name"] = "Runners of " + s.Namespace + "/" + s.Name
		body["description"] = "Made by forge-operator for the HaganeRunnerScaleSet " + s.Namespace + "/" + s.Name +
			"; it authenticates with the scale set's SVID."
		raw, _ = json.Marshal(body)
		c, err := conn.api.CreateBotWithBodyWithResponse(ctx, org, "application/json", bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("making the scaler bot: %w", err)
		}
		if c.StatusCode() != http.StatusCreated {
			return &agentBlocked{reasonScalerBotRefused, haganeErr("making the bot "+login, c, nil, http.StatusCreated).Error()}, nil
		}
	case http.StatusOK:
		// Bound and narrowed again: Hagane keeps its SVIDs if nothing
		// changed.
		u, err := conn.api.UpdateBotWithBodyWithResponse(ctx, org, login, "application/json", bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("binding the scaler bot: %w", err)
		}
		if u.StatusCode() != http.StatusOK {
			return &agentBlocked{reasonScalerBotRefused, haganeErr("binding the bot "+login, u, nil, http.StatusOK).Error()}, nil
		}
	default:
		return nil, haganeErr("the scaler bot", g, nil, http.StatusOK)
	}
	owner := "owner"
	m, err := conn.api.SetOrgMemberWithResponse(ctx, org, login, hapi.SetOrgMember{Role: &owner})
	if err != nil {
		return nil, fmt.Errorf("adding the scaler bot to %s: %w", org, err)
	}
	if m.StatusCode() != http.StatusOK && m.StatusCode() != http.StatusCreated {
		return &agentBlocked{reasonScalerBotRefused, haganeErr("making "+login+" an owner of "+org, m, nil, http.StatusOK).Error()}, nil
	}
	s.Status.ScalerBot, s.Status.ScalerBotHagane = login, ident.hagane.Name
	s.Status.SpiffeID = ident.id
	return nil, nil
}

// removeScalerBot undoes what spec.spiffe made: the scaler bot and the
// ClusterSPIFFEID. A Hagane gone, or no longer reachable, leaves its bot.
func (r *HaganeRunnerScaleSetReconciler) removeScalerBot(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) error {
	if err := deleteClusterSPIFFEIDs(ctx, r.Client, s, r.spireServed(), spiffeRoleScaleSet); err != nil {
		return err
	}
	if s.Status.ScalerBot != "" && s.Status.ScalerBotHagane != "" {
		h := &hyperv1.Hagane{}
		err := r.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: s.Status.ScalerBotHagane}, h)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if err == nil {
			if conn, _, _, err := haganeConnFor(ctx, r.Client, h); err == nil && conn != nil {
				d, err := conn.api.DeleteBotWithResponse(ctx, s.Spec.Org, s.Status.ScalerBot)
				if err := haganeErr("deleting the scaler bot", d, err, http.StatusNoContent, http.StatusNotFound); err != nil {
					return err
				}
			}
		}
	}
	s.Status.ScalerBot, s.Status.ScalerBotHagane, s.Status.SpiffeID = "", "", ""
	s.Status.Credential = hyperv1.HaganeCredentialToken
	return nil
}

// deleteHaganeRotationJob deletes the token rotation CronJob and its RBAC,
// which a scale set on SPIFFE has no use for.
func (r *HaganeRunnerScaleSetReconciler) deleteHaganeRotationJob(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) error {
	name := haganeRotationName(s)
	var errs []error
	for _, obj := range []client.Object{&batchv1.CronJob{}, &rbacv1.RoleBinding{}, &rbacv1.Role{}, &corev1.ServiceAccount{}} {
		obj.SetName(name)
		obj.SetNamespace(s.Namespace)
		if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			errs = append(errs, client.IgnoreNotFound(err))
			continue
		}
		if !metav1.IsControlledBy(obj, s) {
			continue
		}
		errs = append(errs, client.IgnoreNotFound(r.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground))))
	}
	return errors.Join(errs...)
}

// spireServed is whether spire-controller-manager's CRD is installed.
func (r *HaganeRunnerScaleSetReconciler) spireServed() bool {
	if r.SpireServed != nil {
		return *r.SpireServed
	}
	return kindServed(r.RESTMapper(), clusterSPIFFEIDGVK)
}
