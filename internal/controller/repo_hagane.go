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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	g "code.gitea.io/sdk/gitea"
	hapi "github.com/hyperspike/hagane/client"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// A Repo on a Hagane: an Org's, made by the operator's bot, which owns the
// org. A User's repos wait on Users on Hagane (R5).

// repoIgnoredOnHagane names the Repo's settings Hagane has nothing like,
// or that only matter when Gitea makes the repository.
func repoIgnoredOnHagane(repo *hyperv1.Repo) []string {
	var out []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"issue_labels", repo.Spec.IssueLabels != ""},
		{"gitignores", repo.Spec.Gitignores != ""},
		{"license", repo.Spec.License != ""},
		{"readme", repo.Spec.Readme != ""},
		{"trust_model", repo.Spec.TrustModel != ""},
		{"settings", repo.Spec.Settings != nil},
		{"agents", len(repo.Spec.Agents) > 0},
	} {
		if f.set {
			out = append(out, f.name)
		}
	}
	return out
}

// repoHaganeOrg is the Hagane org a Repo belongs to, when its owner is an
// Org on a Hagane.
func (r *RepoReconciler) repoHaganeOrg(ctx context.Context, repo *hyperv1.Repo) (*hyperv1.Org, error) {
	if repo.Spec.Org == nil {
		if repo.Spec.User == nil {
			return nil, nil
		}
		u := &hyperv1.User{}
		key := types.NamespacedName{Name: repo.Spec.User.Name, Namespace: refNamespace(repo.Spec.User.Namespace, repo.Namespace)}
		if err := r.Get(ctx, key, u); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		if onHagane(u.Spec.Instance) {
			return nil, errUserRepoOnHagane
		}
		return nil, nil
	}
	o := &hyperv1.Org{}
	key := types.NamespacedName{Name: repo.Spec.Org.Name, Namespace: refNamespace(repo.Spec.Org.Namespace, repo.Namespace)}
	if err := r.Get(ctx, key, o); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !onHagane(o.Spec.Instance) {
		return nil, nil
	}
	return o, nil
}

var errUserRepoOnHagane = errors.New("a User's repositories on Hagane aren't made by the operator yet: give the Repo an Org")

func (r *RepoReconciler) reconcileRepoOnHagane(ctx context.Context, repo *hyperv1.Repo, org *hyperv1.Org) (ctrl.Result, error) {
	deleting := repo.GetDeletionTimestamp() != nil
	conn, reason, msg, err := haganeFor(ctx, r.Client, org.Spec.Instance, org.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if conn == nil || !org.Status.Provisioned {
		if deleting && (!repo.Status.Provisioned || reason == reasonHaganeNotFound) {
			return ctrl.Result{}, r.removeFinalizer(ctx, repo)
		}
		if conn != nil {
			reason, msg = "OwnerNotReady", fmt.Sprintf("waiting for org %q to be made in Hagane", org.Name)
		}
		markCondition(repo, &repo.Status.Conditions, conditionReady, metav1.ConditionFalse, reason, msg)
		return waitHagane(), nil
	}
	owner, name := org.GiteaName(), repo.GiteaName()
	if deleting {
		if controllerutil.ContainsFinalizer(repo, repoFinalizer) && repo.Status.Provisioned {
			resp, err := conn.api.DeleteRepositoryWithResponse(ctx, owner, name)
			if err := haganeErr("deleting "+owner+"/"+name, resp, err, http.StatusNoContent, http.StatusAccepted,
				http.StatusNotFound); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, repo)
	}
	if controllerutil.AddFinalizer(repo, repoFinalizer) {
		if err := r.Update(ctx, repo); err != nil {
			return ctrl.Result{}, err
		}
	}

	s := &haganeRepo{c: r.Client, api: conn.api, owner: owner, name: name, repo: repo, org: org}
	if err := s.upsert(ctx); err != nil {
		markCondition(repo, &repo.Status.Conditions, conditionReady, metav1.ConditionFalse, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	repo.Status.Provisioned = true
	if repo.Status.Managed == nil {
		repo.Status.Managed = &hyperv1.RepoManagedStatus{}
	}
	m := repo.Status.Managed
	err = errors.Join(
		s.topics(ctx),
		s.collaborators(ctx),
		s.teams(ctx),
		s.deployKeys(ctx),
		s.labels(ctx),
		s.rulesets(ctx),
		s.mirror(ctx),
		syncHaganeWebhooks(ctx, r.Client, repo.Namespace, repoHaganeHooks(conn.api, owner, name), repo.Spec.Webhooks, &m.Webhooks),
		syncActions(ctx, r.Client, repo.Namespace, haganeActions{ctx: ctx, api: conn.api, owner: owner, repo: name},
			repo.Spec.Actions, &repo.Status.Actions),
	)
	if err != nil {
		markCondition(repo, &repo.Status.Conditions, conditionReady, metav1.ConditionFalse, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	text := "the repository exists in the Hagane " + conn.hagane.Name + " and matches the spec"
	if ignored := repoIgnoredOnHagane(repo); len(ignored) > 0 {
		text += "; Hagane has no " + strings.Join(ignored, ", ") + " for a repository here, so those are ignored"
	}
	if len(s.notes) > 0 {
		text += "; " + strings.Join(s.notes, "; ")
	}
	markCondition(repo, &repo.Status.Conditions, conditionReady, metav1.ConditionTrue, reasonSynced, text)
	return ctrl.Result{}, nil
}

// haganeRepo syncs one repository's settings.
type haganeRepo struct {
	c           client.Reader
	api         *hapi.ClientWithResponses
	owner, name string
	repo        *hyperv1.Repo
	org         *hyperv1.Org
	notes       []string
}

func (s *haganeRepo) full() string { return s.owner + "/" + s.name }

func (s *haganeRepo) managed() *hyperv1.RepoManagedStatus { return s.repo.Status.Managed }

func haganeVisibility(private bool) hapi.Visibility {
	if private {
		return hapi.Private
	}
	return hapi.Public
}

// upsert makes the repository, or adopts one of its name, and sets its
// description, visibility, default branch, template and archived flags.
func (s *haganeRepo) upsert(ctx context.Context) error {
	spec := s.repo.Spec
	got, err := s.api.GetRepositoryWithResponse(ctx, s.owner, s.name)
	if err := haganeErr("reading "+s.full(), got, err, http.StatusOK, http.StatusNotFound); err != nil {
		return err
	}
	vis := haganeVisibility(spec.Private)
	if got.StatusCode() == http.StatusNotFound {
		b := hapi.CreateRepository{Name: s.name, AutoInit: new(spec.AutoInit), Visibility: &vis}
		if spec.Description != "" {
			b.Description = new(spec.Description)
		}
		if spec.DefaultBranch != "" {
			b.DefaultBranch = new(spec.DefaultBranch)
		}
		made, err := s.api.CreateOrgRepositoryWithResponse(ctx, s.owner, nil, b)
		if err := haganeErr("creating "+s.full(), made, err, http.StatusCreated); err != nil {
			return err
		}
		if !spec.Template && !spec.Archived {
			return nil
		}
		got, err = s.api.GetRepositoryWithResponse(ctx, s.owner, s.name)
		if err := haganeErr("reading "+s.full(), got, err, http.StatusOK); err != nil {
			return err
		}
	}
	cur := got.JSON200
	var up hapi.UpdateRepository
	changed := false
	if d := derefString(cur.Description); d != spec.Description {
		up.Description, changed = new(spec.Description), true
	}
	if cur.Visibility != vis && (cur.Visibility == hapi.Public || cur.Visibility == hapi.Private) {
		up.Visibility, changed = &vis, true
	}
	if spec.DefaultBranch != "" && cur.DefaultBranch != spec.DefaultBranch {
		up.DefaultBranch, changed = new(spec.DefaultBranch), true
	}
	if cur.IsTemplate != spec.Template {
		up.IsTemplate, changed = new(spec.Template), true
	}
	if cur.Archived != spec.Archived {
		up.Archived, changed = new(spec.Archived), true
	}
	if !changed {
		return nil
	}
	resp, err := s.api.UpdateRepositoryWithResponse(ctx, s.owner, s.name, nil, up)
	return haganeErr("updating "+s.full(), resp, err, http.StatusOK)
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// topics sets the spec's topics, keeping those added by people.
func (s *haganeRepo) topics(ctx context.Context) error {
	got, err := s.api.GetRepositoryWithResponse(ctx, s.owner, s.name)
	if err := haganeErr("reading "+s.full(), got, err, http.StatusOK); err != nil {
		return err
	}
	var have []string
	if got.JSON200.Topics != nil {
		have = *got.JSON200.Topics
	}
	want := slices.DeleteFunc(slices.Clone(have), func(t string) bool {
		return slices.Contains(s.managed().Topics, t) && !slices.Contains(s.repo.Spec.Topics, t)
	})
	for _, t := range s.repo.Spec.Topics {
		if !slices.Contains(want, strings.ToLower(t)) {
			want = append(want, strings.ToLower(t))
		}
	}
	if slices.Equal(want, have) {
		s.managed().Topics = s.repo.Spec.Topics
		return nil
	}
	if want == nil {
		want = []string{}
	}
	resp, err := s.api.ReplaceTopicsWithResponse(ctx, s.owner, s.name, hapi.Topics{Topics: want})
	if err := haganeErr("setting "+s.full()+"'s topics", resp, err, http.StatusOK, http.StatusNoContent); err != nil {
		return err
	}
	s.managed().Topics = s.repo.Spec.Topics
	return nil
}

// haganeRole is the Hagane role for a Gitea permission.
func haganeRole(permission string) string {
	if permission == "" {
		return roleWrite
	}
	return permission
}

// collaborators adds the spec's collaborators with their roles, and
// removes those the operator added that left the spec.
func (s *haganeRepo) collaborators(ctx context.Context) error {
	have := map[string]string{}
	for cursor := (*string)(nil); ; {
		resp, err := s.api.ListCollaboratorsWithResponse(ctx, s.owner, s.name, &hapi.ListCollaboratorsParams{Cursor: cursor})
		if err := haganeErr("listing "+s.full()+"'s collaborators", resp, err, http.StatusOK); err != nil {
			return err
		}
		for _, c := range resp.JSON200.Items {
			have[strings.ToLower(c.Login)] = c.Role
		}
		if cursor = resp.JSON200.NextCursor; cursor == nil || *cursor == "" {
			break
		}
	}
	var errs []error
	var made []string
	for _, c := range s.repo.Spec.Collaborators {
		role := haganeRole(c.Permission)
		if have[strings.ToLower(c.User)] != role {
			resp, err := s.api.SetCollaboratorWithResponse(ctx, s.owner, s.name, c.User, hapi.SetCollaborator{Role: role})
			if err := haganeErr("adding "+c.User+" to "+s.full(), resp, err, http.StatusOK, http.StatusCreated,
				http.StatusNoContent); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		made = append(made, c.User)
	}
	for _, old := range s.managed().Collaborators {
		if slices.ContainsFunc(s.repo.Spec.Collaborators, func(c hyperv1.RepoCollaborator) bool {
			return strings.EqualFold(c.User, old)
		}) {
			continue
		}
		resp, err := s.api.RemoveCollaboratorWithResponse(ctx, s.owner, s.name, old)
		if err := haganeErr("removing "+old+" from "+s.full(), resp, err, http.StatusNoContent, http.StatusNotFound); err != nil {
			errs = append(errs, err)
			made = append(made, old)
		}
	}
	s.managed().Collaborators = made
	return errors.Join(errs...)
}

// teamRole is the role a team of the Org has on its repositories: its
// spec permission, write when it has none.
func (s *haganeRepo) teamRole(team string) string {
	for _, t := range s.org.Spec.Teams {
		if t.Name != team {
			continue
		}
		switch t.Permission {
		case roleRead, roleWrite:
			return t.Permission
		case roleAdmin, "owner":
			return roleAdmin
		}
	}
	return roleWrite
}

// teamHas is the role team has on the repository, "" for none.
func (s *haganeRepo) teamHas(ctx context.Context, team string) (string, error) {
	for cursor := (*string)(nil); ; {
		resp, err := s.api.ListTeamRepositoriesWithResponse(ctx, s.owner, haganeTeamSlug(team),
			&hapi.ListTeamRepositoriesParams{Cursor: cursor})
		if err := haganeErr("listing the team "+team+"'s repositories", resp, err, http.StatusOK); err != nil {
			return "", err
		}
		for _, tr := range resp.JSON200.Items {
			if tr.Repository == s.name {
				return tr.Role, nil
			}
		}
		if cursor = resp.JSON200.NextCursor; cursor == nil || *cursor == "" {
			return "", nil
		}
	}
}

// teams gives the spec's teams their Org's access, and takes it from those the
// operator gave it that left the spec.
func (s *haganeRepo) teams(ctx context.Context) error {
	var errs []error
	var made []string
	for _, t := range s.repo.Spec.Teams {
		role, err := s.teamHas(ctx, t)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if role == s.teamRole(t) {
			made = append(made, t)
			continue
		}
		resp, err := s.api.SetTeamRepositoryWithResponse(ctx, s.owner, haganeTeamSlug(t), s.name, hapi.SetTeamRepository{Role: s.teamRole(t)})
		if err := haganeErr("giving the team "+t+" "+s.full(), resp, err, http.StatusOK, http.StatusCreated,
			http.StatusNoContent); err != nil {
			errs = append(errs, err)
			continue
		}
		made = append(made, t)
	}
	for _, old := range s.managed().Teams {
		if slices.Contains(s.repo.Spec.Teams, old) {
			continue
		}
		resp, err := s.api.RemoveTeamRepositoryWithResponse(ctx, s.owner, haganeTeamSlug(old), s.name)
		if err := haganeErr("taking "+s.full()+" from the team "+old, resp, err, http.StatusNoContent,
			http.StatusNotFound); err != nil {
			errs = append(errs, err)
			made = append(made, old)
		}
	}
	s.managed().Teams = made
	return errors.Join(errs...)
}

// deployKeys adds the spec's keys, by title, replacing one whose key or
// access changed, and deletes those the operator added that left the spec.
func (s *haganeRepo) deployKeys(ctx context.Context) error {
	resp, err := s.api.ListDeployKeysWithResponse(ctx, s.owner, s.name)
	if err := haganeErr("listing "+s.full()+"'s deploy keys", resp, err, http.StatusOK); err != nil {
		return err
	}
	have := map[string]hapi.DeployKey{}
	for _, k := range resp.JSON200.Items {
		have[k.Title] = k
	}
	var errs []error
	var made []string
	for _, k := range s.repo.Spec.DeployKeys {
		key := k.PublicKey
		if k.PublicKeySecretRef != nil {
			v, _, err := secretValue(ctx, s.c, s.repo.Namespace, *k.PublicKeySecretRef)
			if err != nil {
				errs = append(errs, fmt.Errorf("deploy key %s: %w", k.Title, err))
				continue
			}
			key = v
		}
		key = strings.TrimSpace(key)
		write := k.ReadOnly != nil && !*k.ReadOnly
		if cur, ok := have[k.Title]; ok {
			if sameKey(cur.PublicKey, key) && cur.Write == write {
				made = append(made, k.Title)
				continue
			}
			del, err := s.api.DeleteDeployKeyWithResponse(ctx, s.owner, s.name, cur.Id)
			if err := haganeErr("replacing the deploy key "+k.Title, del, err, http.StatusNoContent, http.StatusNotFound); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		add, err := s.api.AddDeployKeyWithResponse(ctx, s.owner, s.name, hapi.AddDeployKey{Title: k.Title, Key: key, Write: new(write)})
		if err := haganeErr("adding the deploy key "+k.Title, add, err, http.StatusCreated, http.StatusOK); err != nil {
			errs = append(errs, err)
			continue
		}
		made = append(made, k.Title)
	}
	for _, old := range s.managed().DeployKeys {
		cur, ok := have[old]
		if !ok || slices.ContainsFunc(s.repo.Spec.DeployKeys, func(k hyperv1.DeployKey) bool { return k.Title == old }) {
			continue
		}
		del, err := s.api.DeleteDeployKeyWithResponse(ctx, s.owner, s.name, cur.Id)
		if err := haganeErr("deleting the deploy key "+old, del, err, http.StatusNoContent, http.StatusNotFound); err != nil {
			errs = append(errs, err)
			made = append(made, old)
		}
	}
	s.managed().DeployKeys = made
	return errors.Join(errs...)
}

// sameKey compares two public keys by type and key, ignoring comments.
func sameKey(a, b string) bool {
	fa, fb := strings.Fields(a), strings.Fields(b)
	return len(fa) >= 2 && len(fb) >= 2 && fa[0] == fb[0] && fa[1] == fb[1]
}

// labels makes the spec's labels, updating those that differ, and deletes
// those the operator made that left the spec.
func (s *haganeRepo) labels(ctx context.Context) error {
	have := map[string]hapi.Label{}
	for cursor := (*string)(nil); ; {
		resp, err := s.api.ListLabelsWithResponse(ctx, s.owner, s.name, &hapi.ListLabelsParams{Cursor: cursor})
		if err := haganeErr("listing "+s.full()+"'s labels", resp, err, http.StatusOK); err != nil {
			return err
		}
		for _, l := range resp.JSON200.Items {
			if l.Org == nil || !*l.Org {
				have[l.Name] = l
			}
		}
		if cursor = resp.JSON200.NextCursor; cursor == nil || *cursor == "" {
			break
		}
	}
	var errs []error
	var made []string
	for _, l := range s.repo.Spec.Labels {
		color := strings.TrimPrefix(strings.ToLower(l.Color), "#")
		cur, ok := have[l.Name]
		switch {
		case !ok:
			resp, err := s.api.CreateLabelWithResponse(ctx, s.owner, s.name, hapi.CreateLabel{Name: l.Name, Color: color,
				Description: new(l.Description), Exclusive: new(l.Exclusive)})
			if err := haganeErr("creating the label "+l.Name, resp, err, http.StatusCreated); err != nil {
				errs = append(errs, err)
				continue
			}
		case strings.TrimPrefix(strings.ToLower(cur.Color), "#") != color || cur.Description != l.Description ||
			cur.Exclusive != l.Exclusive:
			resp, err := s.api.UpdateLabelWithResponse(ctx, s.owner, s.name, cur.Id, hapi.UpdateLabel{Color: new(color),
				Description: new(l.Description), Exclusive: new(l.Exclusive)})
			if err := haganeErr("updating the label "+l.Name, resp, err, http.StatusOK); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		made = append(made, l.Name)
	}
	for _, old := range s.managed().Labels {
		cur, ok := have[old]
		if !ok || slices.ContainsFunc(s.repo.Spec.Labels, func(l hyperv1.Label) bool { return l.Name == old }) {
			continue
		}
		resp, err := s.api.DeleteLabelWithResponse(ctx, s.owner, s.name, cur.Id)
		if err := haganeErr("deleting the label "+old, resp, err, http.StatusNoContent, http.StatusNotFound); err != nil {
			errs = append(errs, err)
			made = append(made, old)
		}
	}
	s.managed().Labels = made
	return errors.Join(errs...)
}

// rulesetFor is the ruleset a branch protection becomes, and what of it
// Hagane can't express.
func rulesetFor(bp hyperv1.BranchProtection) (hapi.CreateRuleset, []string) {
	pattern := bp.Rule
	if !strings.HasPrefix(pattern, "refs/") {
		pattern = "refs/heads/" + pattern
	}
	rs := hapi.CreateRuleset{
		Name:        bp.Rule,
		Target:      new(hapi.RulesetTargetBranch),
		Enforcement: new(hapi.RulesetEnforcementActive),
		Conditions:  hapi.RulesetConditions{RefName: hapi.PatternCondition{Include: []string{pattern}}},
		Rules:       []hapi.RulesetRule{{Type: hapi.Deletion}},
	}
	var dropped []string
	if !bp.EnableForcePush {
		rs.Rules = append(rs.Rules, hapi.RulesetRule{Type: hapi.NonFastForward})
	}
	if !bp.EnablePush || bp.RequiredApprovals > 0 {
		p := &hapi.PullRequestRuleParameters{RequiredApprovingReviewCount: new(int(bp.RequiredApprovals))}
		if bp.DismissStaleApprovals {
			p.DismissStaleReviewsOnPush = new(true)
		}
		rs.Rules = append(rs.Rules, hapi.RulesetRule{Type: hapi.PullRequest, Parameters: p})
	}
	if bp.EnableStatusCheck && len(bp.StatusCheckContexts) > 0 {
		checks := make([]hapi.RequiredStatusCheck, 0, len(bp.StatusCheckContexts))
		for _, c := range bp.StatusCheckContexts {
			checks = append(checks, hapi.RequiredStatusCheck{Context: c})
		}
		rs.Rules = append(rs.Rules, hapi.RulesetRule{Type: hapi.RequiredStatusChecks,
			Parameters: &hapi.PullRequestRuleParameters{RequiredStatusChecks: &checks}})
	}
	if bp.RequireSignedCommits {
		rs.Rules = append(rs.Rules, hapi.RulesetRule{Type: hapi.RequiredSignatures})
	}
	bypass := make([]hapi.BypassActor, 0, len(bp.BypassAllowlistUsers)+len(bp.BypassAllowlistTeams))
	for _, u := range bp.BypassAllowlistUsers {
		bypass = append(bypass, hapi.BypassActor{Kind: hapi.BypassActorKindUser, Name: u})
	}
	for _, t := range bp.BypassAllowlistTeams {
		bypass = append(bypass, hapi.BypassActor{Kind: hapi.BypassActorKindTeam, Name: haganeTeamSlug(t)})
	}
	if len(bypass) > 0 {
		rs.BypassActors = &bypass
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"push allowlists", len(bp.PushAllowlistUsers)+len(bp.PushAllowlistTeams) > 0 || bp.PushAllowlistDeployKeys},
		{"force-push allowlists", len(bp.ForcePushAllowlistUsers)+len(bp.ForcePushAllowlistTeams) > 0 ||
			bp.ForcePushAllowlistDeployKeys},
		{"merge allowlists", len(bp.MergeAllowlistUsers)+len(bp.MergeAllowlistTeams) > 0},
		{"approval allowlists", len(bp.ApprovalsAllowlistUsers)+len(bp.ApprovalsAllowlistTeams) > 0},
		{"blockOnRejectedReviews", bp.BlockOnRejectedReviews},
		{"blockOnOfficialReviewRequests", bp.BlockOnOfficialReviewRequests},
		{"blockOnOutdatedBranch", bp.BlockOnOutdatedBranch},
		{"file patterns", bp.ProtectedFilePatterns != "" || bp.UnprotectedFilePatterns != ""},
	} {
		if f.set {
			dropped = append(dropped, f.name)
		}
	}
	return rs, dropped
}

// rulesets makes each branch protection a ruleset of the same name, and
// deletes those the operator made that left the spec.
func (s *haganeRepo) rulesets(ctx context.Context) error {
	have := map[string]hapi.Ruleset{}
	for cursor := (*string)(nil); ; {
		resp, err := s.api.ListRepoRulesetsWithResponse(ctx, s.owner, s.name, &hapi.ListRepoRulesetsParams{Cursor: cursor})
		if err := haganeErr("listing "+s.full()+"'s rulesets", resp, err, http.StatusOK); err != nil {
			return err
		}
		for _, rs := range resp.JSON200.Items {
			if rs.Level == hapi.RulesetLevelRepo || rs.Level == "" {
				have[rs.Name] = rs
			}
		}
		if cursor = resp.JSON200.NextCursor; cursor == nil || *cursor == "" {
			break
		}
	}
	var errs []error
	var made []string
	for _, bp := range s.repo.Spec.BranchProtections {
		want, dropped := rulesetFor(bp)
		if len(dropped) > 0 {
			s.notes = append(s.notes, fmt.Sprintf("the protection of %s has no %s on Hagane", bp.Rule, strings.Join(dropped, ", ")))
		}
		if cur, ok := have[bp.Rule]; ok && sameRuleset(cur, want) {
			made = append(made, bp.Rule)
			continue
		} else if ok {
			resp, err := s.api.UpdateRepoRulesetWithResponse(ctx, s.owner, s.name, cur.Id, hapi.UpdateRuleset{
				BypassActors: orEmpty(want.BypassActors), Conditions: &want.Conditions, Enforcement: want.Enforcement,
				Rules: &want.Rules, Target: want.Target})
			if err := haganeErr("updating the ruleset "+bp.Rule, resp, err, http.StatusOK); err != nil {
				errs = append(errs, err)
				continue
			}
		} else {
			resp, err := s.api.CreateRepoRulesetWithResponse(ctx, s.owner, s.name, want)
			if err := haganeErr("creating the ruleset "+bp.Rule, resp, err, http.StatusCreated); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		made = append(made, bp.Rule)
	}
	for _, old := range s.managed().BranchProtections {
		cur, ok := have[old]
		if !ok || slices.ContainsFunc(s.repo.Spec.BranchProtections, func(bp hyperv1.BranchProtection) bool { return bp.Rule == old }) {
			continue
		}
		resp, err := s.api.DeleteRepoRulesetWithResponse(ctx, s.owner, s.name, cur.Id)
		if err := haganeErr("deleting the ruleset "+old, resp, err, http.StatusNoContent, http.StatusNotFound); err != nil {
			errs = append(errs, err)
			made = append(made, old)
		}
	}
	s.managed().BranchProtections = made
	return errors.Join(errs...)
}

// sameRuleset is whether a ruleset already says what want does.
func sameRuleset(cur hapi.Ruleset, want hapi.CreateRuleset) bool {
	bypass := []hapi.BypassActor{}
	if want.BypassActors != nil {
		bypass = *want.BypassActors
	}
	have := cur.BypassActors
	if have == nil {
		have = []hapi.BypassActor{}
	}
	a, _ := json.Marshal([]any{cur.Conditions.RefName, cur.Rules, have, cur.Enforcement, cur.Target})
	b, _ := json.Marshal([]any{want.Conditions.RefName, want.Rules, bypass, *want.Enforcement, *want.Target})
	return string(a) == string(b)
}

func orEmpty[T any](p *[]T) *[]T {
	if p == nil {
		return &[]T{}
	}
	return p
}

// mirror keeps one push mirror to spec.push_mirror's remote, matched by
// URL, and removes it when the spec drops it.
func (s *haganeRepo) mirror(ctx context.Context) error {
	resp, err := s.api.ListRepoMirrorsWithResponse(ctx, s.owner, s.name)
	if err := haganeErr("listing "+s.full()+"'s mirrors", resp, err, http.StatusOK); err != nil {
		return err
	}
	m := s.repo.Spec.Mirror
	var errs []error
	found := false
	for _, cur := range resp.JSON200.Items {
		if cur.Direction != hapi.RepoMirrorDirection(hapi.CreateMirrorPush) {
			continue
		}
		if m != nil && m.Enable && cur.Url == m.RemoteURL {
			found = true
			continue
		}
		if m != nil && strings.HasPrefix(cur.Url, m.RemoteURL) {
			del, err := s.api.DeleteRepoMirrorWithResponse(ctx, s.owner, s.name, cur.Id)
			errs = append(errs, haganeErr("deleting a mirror of "+s.full(), del, err, http.StatusNoContent, http.StatusNotFound))
		}
	}
	if m == nil || !m.Enable || found {
		return errors.Join(errs...)
	}
	b := hapi.CreateRepoMirror{Direction: hapi.CreateMirrorPush, Url: m.RemoteURL}
	if m.UserName != "" {
		b.Username = new(m.UserName)
	}
	if m.Password != "" {
		b.Secret = new(m.Password)
	}
	if d, err := time.ParseDuration(m.Interval); err == nil && d > 0 {
		b.EverySeconds = new(int(d.Seconds()))
	}
	made, err := s.api.CreateRepoMirrorWithResponse(ctx, s.owner, s.name, b)
	errs = append(errs, haganeErr("making a push mirror of "+s.full(), made, err, http.StatusCreated))
	return errors.Join(errs...)
}

// haganeActions is a repository's Actions secrets and variables on Hagane,
// as syncActions writes them.
type haganeActions struct {
	ctx         context.Context
	api         *hapi.ClientWithResponses
	owner, repo string
}

var _ actionsTarget = haganeActions{}

// giteaResp gives syncActions the status it reads.
func giteaResp(r *http.Response) *g.Response {
	if r == nil {
		return nil
	}
	return &g.Response{Response: r}
}

func (t haganeActions) putSecret(name, value string) (*g.Response, error) {
	resp, err := t.api.PutRepoSecretWithResponse(t.ctx, t.owner, t.repo, name, hapi.PutActionsSecret{Value: value})
	if err != nil {
		return nil, err
	}
	return giteaResp(resp.HTTPResponse), haganeErr("writing the secret "+name, resp, nil, http.StatusOK,
		http.StatusCreated, http.StatusNoContent)
}

func (t haganeActions) deleteSecret(name string) (*g.Response, error) {
	resp, err := t.api.DeleteRepoSecretWithResponse(t.ctx, t.owner, t.repo, name)
	if err != nil {
		return nil, err
	}
	return giteaResp(resp.HTTPResponse), haganeErr("deleting the secret "+name, resp, nil, http.StatusNoContent)
}

func (t haganeActions) getVariable(name string) (string, *g.Response, error) {
	resp, err := t.api.ListRepoVariablesWithResponse(t.ctx, t.owner, t.repo)
	if err := haganeErr("listing variables", resp, err, http.StatusOK); err != nil {
		return "", nil, err
	}
	for _, v := range resp.JSON200.Items {
		if v.Name == name {
			return v.Value, giteaResp(resp.HTTPResponse), nil
		}
	}
	return "", &g.Response{Response: &http.Response{StatusCode: http.StatusNotFound}},
		fmt.Errorf("no variable %s", name)
}

func (t haganeActions) putVariable(name, value string) (*g.Response, error) {
	resp, err := t.api.PutRepoVariableWithResponse(t.ctx, t.owner, t.repo, name, hapi.PutActionsVariable{Value: value})
	if err != nil {
		return nil, err
	}
	return giteaResp(resp.HTTPResponse), haganeErr("writing the variable "+name, resp, nil, http.StatusOK,
		http.StatusCreated, http.StatusNoContent)
}

func (t haganeActions) createVariable(name, value string) (*g.Response, error) {
	return t.putVariable(name, value)
}

func (t haganeActions) updateVariable(name, value string) (*g.Response, error) {
	return t.putVariable(name, value)
}

func (t haganeActions) deleteVariable(name string) (*g.Response, error) {
	resp, err := t.api.DeleteRepoVariableWithResponse(t.ctx, t.owner, t.repo, name)
	if err != nil {
		return nil, err
	}
	return giteaResp(resp.HTTPResponse), haganeErr("deleting the variable "+name, resp, nil, http.StatusNoContent)
}
