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

	hapi "github.com/hyperspike/hagane/client"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// An Org on a Hagane: made in the Hagane's enterprise by the operator's
// bot, which owns it. Hagane's orgs have a login and a name; a team has a
// name, a description and members.

// ownersTeam is Gitea's team of an org's owners. On Hagane owners are a
// role only a person grants (with a passkey), so it isn't a team.
const ownersTeam = "Owners"

// haganeTeamSlug is the slug of a team named name: lower case, runs of
// other than letters and digits a hyphen.
func haganeTeamSlug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// orgIgnoredOnHagane names the Org's settings Hagane has nothing like.
func orgIgnoredOnHagane(org *hyperv1.Org) []string {
	var out []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"description", org.Spec.Description != ""},
		{"website", org.Spec.Website != ""},
		{"location", org.Spec.Location != ""},
		{"visibility", org.Spec.Visibility != "" && org.Spec.Visibility != "public"},
		{"actions", org.Spec.Actions != nil},
	} {
		if f.set {
			out = append(out, f.name)
		}
	}
	return out
}

func (r *OrgReconciler) reconcileOrgOnHagane(ctx context.Context, org *hyperv1.Org, deleting bool) (ctrl.Result, error) {
	conn, reason, msg, err := haganeFor(ctx, r.Client, org.Spec.Instance, org.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if conn == nil {
		if deleting && (!org.Status.Provisioned || reason == reasonHaganeNotFound) {
			return ctrl.Result{}, r.removeFinalizer(ctx, org)
		}
		r.setCondition(org, conditionReady, metav1.ConditionFalse, reason, msg)
		return waitHagane(), nil
	}
	name := org.GiteaName()
	if deleting {
		if controllerutil.ContainsFinalizer(org, orgFinalizer) && org.Status.Provisioned {
			resp, err := conn.api.DeleteOrganizationWithResponse(ctx, name)
			if err := haganeErr("deleting the org "+name, resp, err, http.StatusNoContent, http.StatusAccepted,
				http.StatusNotFound); err != nil {
				r.warn(org, "DeleteFailed", "Delete", err.Error())
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, org)
	}

	if err := r.upsertHaganeOrg(ctx, conn, org); err != nil {
		r.warn(org, "SyncFailed", "Sync", err.Error())
		r.setCondition(org, conditionReady, metav1.ConditionFalse, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	org.Status.Provisioned = true
	errs := []error{
		syncHaganeWebhooks(ctx, r.Client, org.Namespace, orgHaganeHooks(conn.api, name), org.Spec.Webhooks, &org.Status.Webhooks),
		r.syncHaganeTeams(ctx, conn, org),
	}
	if err := errors.Join(errs...); err != nil {
		r.warn(org, "SyncFailed", "Sync", err.Error())
		r.setCondition(org, conditionReady, metav1.ConditionFalse, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	m := "the org exists in the Hagane " + conn.hagane.Name + " and matches the spec"
	if ignored := orgIgnoredOnHagane(org); len(ignored) > 0 {
		m += "; Hagane has no " + strings.Join(ignored, ", ") + " for an org, so those are ignored"
	}
	if slices.ContainsFunc(org.Spec.Teams, func(t hyperv1.Team) bool { return t.Name == ownersTeam }) {
		m += "; the Owners team isn't made: on Hagane a person makes owners"
	}
	r.setCondition(org, conditionReady, metav1.ConditionTrue, reasonSynced, m)
	return ctrl.Result{}, nil
}

// upsertHaganeOrg makes the org, or adopts one of its name, and sets its
// name from spec.fullname.
func (r *OrgReconciler) upsertHaganeOrg(ctx context.Context, conn *haganeConn, org *hyperv1.Org) error {
	name := org.GiteaName()
	got, err := conn.api.GetOrganizationWithResponse(ctx, name)
	if err := haganeErr("reading the org "+name, got, err, http.StatusOK, http.StatusNotFound); err != nil {
		return err
	}
	var full *string
	if org.Spec.FullName != "" {
		full = new(org.Spec.FullName)
	}
	if got.StatusCode() == http.StatusNotFound {
		made, err := conn.api.CreateOrganizationWithResponse(ctx, conn.enterprise, hapi.CreateOrganization{Login: name, Name: full})
		if err := haganeErr("creating the org "+name, made, err, http.StatusCreated); err != nil {
			return err
		}
		r.Recorder.Eventf(org, nil, corev1.EventTypeNormal, "Created", "Create", "created org %s in Hagane", name)
		return nil
	}
	if full != nil && got.JSON200.Name != *full {
		up, err := conn.api.UpdateOrganizationWithResponse(ctx, name, hapi.UpdateOrganization{Name: full})
		if err := haganeErr("updating the org "+name, up, err, http.StatusOK); err != nil {
			return err
		}
		r.Recorder.Eventf(org, nil, corev1.EventTypeNormal, "Updated", "Update", "updated org %s in Hagane", name)
	}
	return nil
}

// syncHaganeTeams makes the org's teams those of the spec, with their
// members as their policy says, and deletes the teams the operator made
// that left the spec.
func (r *OrgReconciler) syncHaganeTeams(ctx context.Context, conn *haganeConn, org *hyperv1.Org) error {
	name := org.GiteaName()
	have := map[string]hapi.Team{}
	for cursor := (*string)(nil); ; {
		resp, err := conn.api.ListTeamsWithResponse(ctx, name, &hapi.ListTeamsParams{Cursor: cursor})
		if err := haganeErr("listing "+name+"'s teams", resp, err, http.StatusOK); err != nil {
			return err
		}
		for _, t := range resp.JSON200.Items {
			have[t.Slug] = t
		}
		if cursor = resp.JSON200.NextCursor; cursor == nil || *cursor == "" {
			break
		}
	}
	var errs []error
	var made []string
	for _, t := range org.Spec.Teams {
		if t.Name == ownersTeam {
			continue
		}
		slug := haganeTeamSlug(t.Name)
		if err := r.syncHaganeTeam(ctx, conn, name, slug, t, have); err != nil {
			errs = append(errs, err)
			continue
		}
		made = append(made, t.Name)
	}
	for _, old := range org.Status.Teams {
		if slices.ContainsFunc(org.Spec.Teams, func(t hyperv1.Team) bool { return t.Name == old }) {
			continue
		}
		slug := haganeTeamSlug(old)
		if _, ok := have[slug]; !ok {
			continue
		}
		resp, err := conn.api.DeleteTeamWithResponse(ctx, name, slug)
		if err := haganeErr("deleting the team "+old, resp, err, http.StatusNoContent, http.StatusNotFound); err != nil {
			errs = append(errs, err)
			made = append(made, old)
		}
	}
	org.Status.Teams = made
	return errors.Join(errs...)
}

func (r *OrgReconciler) syncHaganeTeam(ctx context.Context, conn *haganeConn, org, slug string, t hyperv1.Team,
	have map[string]hapi.Team) error {
	cur, ok := have[slug]
	switch {
	case !ok:
		resp, err := conn.api.CreateTeamWithResponse(ctx, org, hapi.CreateTeam{Name: t.Name, Slug: new(slug),
			Description: new(t.Description)})
		if err := haganeErr("creating the team "+t.Name, resp, err, http.StatusCreated); err != nil {
			return err
		}
	case cur.Name != t.Name || cur.Description != t.Description:
		resp, err := conn.api.UpdateTeamWithResponse(ctx, org, slug, hapi.UpdateTeam{Name: new(t.Name),
			Description: new(t.Description)})
		if err := haganeErr("updating the team "+t.Name, resp, err, http.StatusOK); err != nil {
			return err
		}
	}
	if t.IdpGroup != nil {
		return r.linkHaganeTeam(ctx, conn, org, slug, t, cur.IdpGroup)
	}
	if t.MemberPolicy == hyperv1.TeamMembersIgnore || (ok && cur.IdpGroup != nil) {
		// A linked team's members are its group's.
		return nil
	}
	var members []string
	for cursor := (*string)(nil); ; {
		resp, err := conn.api.ListTeamMembersWithResponse(ctx, org, slug, &hapi.ListTeamMembersParams{Cursor: cursor})
		if err := haganeErr("listing the team "+t.Name+"'s members", resp, err, http.StatusOK); err != nil {
			return err
		}
		for _, m := range resp.JSON200.Items {
			members = append(members, strings.ToLower(m.Login))
		}
		if cursor = resp.JSON200.NextCursor; cursor == nil || *cursor == "" {
			break
		}
	}
	var errs []error
	for _, login := range t.Members {
		if slices.Contains(members, strings.ToLower(login)) {
			continue
		}
		resp, err := conn.api.AddTeamMemberWithResponse(ctx, org, slug, login, hapi.SetTeamMember{})
		errs = append(errs, haganeErr("adding "+login+" to the team "+t.Name, resp, err, http.StatusOK,
			http.StatusCreated, http.StatusNoContent))
	}
	if t.MemberPolicy == hyperv1.TeamMembersAdditive {
		return errors.Join(errs...)
	}
	for _, login := range members {
		if slices.ContainsFunc(t.Members, func(m string) bool { return strings.EqualFold(m, login) }) {
			continue
		}
		resp, err := conn.api.RemoveTeamMemberWithResponse(ctx, org, slug, login)
		errs = append(errs, haganeErr("removing "+login+" from the team "+t.Name, resp, err, http.StatusNoContent,
			http.StatusNotFound))
	}
	return errors.Join(errs...)
}

// linkHaganeTeam links the team to the spec's IdP group, unless it already
// is.
func (r *OrgReconciler) linkHaganeTeam(ctx context.Context, conn *haganeConn, org, slug string, t hyperv1.Team,
	cur *hapi.IdpGroup) error {
	want := t.IdpGroup
	if cur != nil && cur.DisplayName == want.Name && (want.Provider == "" || cur.Idp == want.Provider) {
		return nil
	}
	var found []hapi.IdpGroup
	for cursor := (*string)(nil); ; {
		resp, err := conn.api.ListOrgIdpGroupsWithResponse(ctx, org, &hapi.ListOrgIdpGroupsParams{Cursor: cursor})
		if err := haganeErr("listing "+org+"'s IdP groups", resp, err, http.StatusOK); err != nil {
			return err
		}
		for _, g := range resp.JSON200.Items {
			if g.DisplayName == want.Name && (want.Provider == "" || g.Idp == want.Provider) {
				found = append(found, g)
			}
		}
		if cursor = resp.JSON200.NextCursor; cursor == nil || *cursor == "" {
			break
		}
	}
	switch len(found) {
	case 0:
		return fmt.Errorf("team %s: no identity provider has sent a group %q yet", t.Name, want.Name)
	case 1:
	default:
		return fmt.Errorf("team %s: more than one identity provider has a group %q; set idpGroup.provider", t.Name, want.Name)
	}
	resp, err := conn.api.LinkTeamIdpGroupWithResponse(ctx, org, slug, hapi.LinkIdpGroup{GroupId: found[0].Id})
	return haganeErr("linking the team "+t.Name+" to "+want.Name, resp, err, http.StatusOK)
}
