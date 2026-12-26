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
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The forge calls a ForgeAgent makes, as the forge's admin. They use only
// API both Gitea and Forgejo have (see the design's background).

// forgeRepo is the part of a repository the agent reads.
type forgeRepo struct {
	FullName      string `json:"full_name"`
	Fork          bool   `json:"fork"`
	HasActions    bool   `json:"has_actions"`
	DefaultBranch string `json:"default_branch"`
	Parent        *struct {
		FullName string `json:"full_name"`
	} `json:"parent"`
}

// getRepo reads owner/name; found is false when it doesn't exist.
func getRepo(ctx context.Context, call forgeCaller, owner, name string) (repo forgeRepo, found bool, err error) {
	status, err := call(ctx, http.MethodGet, repoPath(owner, name), nil, &repo)
	if status == http.StatusNotFound {
		return repo, false, nil
	}
	return repo, err == nil, err
}

// adminLogin is the name of the account the operator acts as.
func adminLogin(ctx context.Context, call forgeCaller) (string, error) {
	var me struct {
		Login string `json:"login"`
	}
	if _, err := call(ctx, http.MethodGet, "/api/v1/user", nil, &me); err != nil {
		return "", fmt.Errorf("reading the operator's account: %w", err)
	}
	if me.Login == "" {
		return "", fmt.Errorf("the forge didn't name the operator's account")
	}
	return me.Login, nil
}

// forkName is the name of the agent's fork of owner/name in its org:
// <owner>-<name>, since an org holds one fork of a repository and two
// repositories can share a name.
func forkName(owner, name string) string {
	return owner + "-" + name
}

// errForkNameTaken means the agent's org has a repository by the fork's
// name that isn't a fork of the repository.
type errForkNameTaken struct{ fork, repo string }

func (e errForkNameTaken) Error() string {
	return fmt.Sprintf("%s exists and isn't a fork of %s", e.fork, e.repo)
}

// The bodies of the forge calls an agent makes.
type forkOption struct {
	Organization string `json:"organization"`
	Name         string `json:"name"`
}

type branchOption struct {
	New string `json:"new_branch_name"`
	Old string `json:"old_branch_name"`
}

type dispatchOption struct {
	Ref    string         `json:"ref"`
	Inputs dispatchInputs `json:"inputs"`
}

// dispatchInputs are the workflow's inputs, which it checks itself.
type dispatchInputs struct {
	Repo  string `json:"repo"`
	Issue string `json:"issue"`
}

// ensureFork forks owner/name into org as forkName, with Actions off, and
// gives bot write access to it.
func ensureFork(ctx context.Context, call forgeCaller, org, owner, name, bot string) (string, error) {
	fork := forkName(owner, name)
	full := org + "/" + fork
	existing, found, err := getRepo(ctx, call, org, fork)
	if err != nil {
		return full, fmt.Errorf("reading fork %s: %w", full, err)
	}
	if !found {
		if _, err := call(ctx, http.MethodPost, repoPath(owner, name)+"/forks",
			forkOption{Organization: org, Name: fork}, &existing); err != nil {
			return full, fmt.Errorf("forking %s/%s into %s: %w", owner, name, full, err)
		}
	} else if !existing.Fork || existing.Parent == nil || !strings.EqualFold(existing.Parent.FullName, owner+"/"+name) {
		return full, errForkNameTaken{fork: full, repo: owner + "/" + name}
	}
	// A fork's own workflows must never run: the bot pushes to it.
	if existing.HasActions {
		if _, err := call(ctx, http.MethodPatch, repoPath(org, fork), map[string]bool{"has_actions": false}, nil); err != nil {
			return full, fmt.Errorf("turning off Actions in %s: %w", full, err)
		}
	}
	return full, ensureCollaborator(ctx, call, org, fork, bot, "write")
}

// ensureCollaborator gives user perm on owner/name, unless it has it.
func ensureCollaborator(ctx context.Context, call forgeCaller, owner, name, user, perm string) error {
	var got struct {
		Permission string `json:"permission"`
	}
	path := repoPath(owner, name) + "/collaborators/" + url.PathEscape(user)
	status, err := call(ctx, http.MethodGet, path+"/permission", nil, &got)
	if err == nil && got.Permission == perm {
		// The permission endpoint also answers for an owner or admin, who
		// isn't a collaborator; the bot is neither.
		return nil
	}
	if err != nil && status != http.StatusNotFound && status != http.StatusForbidden {
		return fmt.Errorf("reading %s's access to %s/%s: %w", user, owner, name, err)
	}
	if _, err := call(ctx, http.MethodPut, path, map[string]string{"permission": perm}, nil); err != nil {
		return fmt.Errorf("giving %s %s access to %s/%s: %w", user, perm, owner, name, err)
	}
	return nil
}

// openPullsFrom counts the open PRs on owner/name whose head is in fork.
func openPullsFrom(ctx context.Context, call forgeCaller, owner, name, fork string) (int, error) {
	n := 0
	for page := 1; ; page++ {
		var pulls []struct {
			Head struct {
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
		}
		path := fmt.Sprintf("%s/pulls?state=open&page=%d&limit=%d", repoPath(owner, name), page, giteaPageSize)
		status, err := call(ctx, http.MethodGet, path, nil, &pulls)
		if status == http.StatusNotFound {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		for _, p := range pulls {
			if p.Head.Repo != nil && strings.EqualFold(p.Head.Repo.FullName, fork) {
				n++
			}
		}
		if len(pulls) < giteaPageSize {
			return n, nil
		}
	}
}

// deleteForkUnlessOpen deletes fork unless a PR from it to owner/name is
// open; kept reports that it stays.
func deleteForkUnlessOpen(ctx context.Context, call forgeCaller, owner, name, fork string) (kept bool, err error) {
	if owner != "" {
		n, err := openPullsFrom(ctx, call, owner, name, fork)
		if err != nil {
			return true, fmt.Errorf("listing PRs from %s: %w", fork, err)
		}
		if n > 0 {
			return true, nil
		}
	}
	forkOwner, forkRepo, _ := strings.Cut(fork, "/")
	status, err := call(ctx, http.MethodDelete, repoPath(forkOwner, forkRepo), nil, nil)
	if err != nil && status != http.StatusNotFound {
		return true, fmt.Errorf("deleting fork %s: %w", fork, err)
	}
	return false, nil
}

// labelledIssues lists the open issues of owner/name carrying label, oldest
// first.
func labelledIssues(ctx context.Context, call forgeCaller, owner, name, label string) ([]int64, error) {
	var out []int64
	for page := 1; ; page++ {
		var issues []struct {
			Number      int64 `json:"number"`
			PullRequest *struct {
				Merged bool `json:"merged"`
			} `json:"pull_request"`
		}
		path := fmt.Sprintf("%s/issues?state=open&type=issues&labels=%s&page=%d&limit=%d",
			repoPath(owner, name), url.QueryEscape(label), page, giteaPageSize)
		if _, err := call(ctx, http.MethodGet, path, nil, &issues); err != nil {
			return nil, fmt.Errorf("listing %s/%s's issues labelled %s: %w", owner, name, label, err)
		}
		for _, i := range issues {
			if i.PullRequest == nil {
				out = append(out, i.Number)
			}
		}
		if len(issues) < giteaPageSize {
			break
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// claimBranch is the branch in the fork that records that the agent took
// issue n. It is also the branch the job pushes the agent's work to.
func claimBranch(n int64) string {
	return "agent-issue-" + strconv.FormatInt(n, 10)
}

func branchPath(fork, branch string) string {
	owner, name, _ := strings.Cut(fork, "/")
	return repoPath(owner, name) + "/branches/" + url.PathEscape(branch)
}

// claimed reports whether issue n's branch exists in fork.
func claimed(ctx context.Context, call forgeCaller, fork string, n int64) (bool, error) {
	status, err := call(ctx, http.MethodGet, branchPath(fork, claimBranch(n)), nil, nil)
	switch {
	case status == http.StatusNotFound:
		return false, nil
	case err != nil:
		return false, fmt.Errorf("reading %s's branch %s: %w", fork, claimBranch(n), err)
	}
	return true, nil
}

// claim creates issue n's branch in fork from its default branch. taken is
// false when it already exists, so another reconcile claimed it first.
func claim(ctx context.Context, call forgeCaller, fork, from string, n int64) (taken bool, err error) {
	owner, name, _ := strings.Cut(fork, "/")
	status, err := call(ctx, http.MethodPost, repoPath(owner, name)+"/branches",
		branchOption{New: claimBranch(n), Old: from}, nil)
	if status == http.StatusConflict {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claiming %s#%d with branch %s: %w", fork, n, claimBranch(n), err)
	}
	return true, nil
}

// unclaim deletes issue n's branch from fork.
func unclaim(ctx context.Context, call forgeCaller, fork string, n int64) error {
	status, err := call(ctx, http.MethodDelete, branchPath(fork, claimBranch(n)), nil, nil)
	if err != nil && status != http.StatusNotFound {
		return err
	}
	return nil
}

// dispatch starts the home repository's workflow on owner/name#n.
func dispatch(ctx context.Context, call forgeCaller, home string, repo string, n int64) error {
	owner, name, _ := strings.Cut(home, "/")
	path := repoPath(owner, name) + "/actions/workflows/" + forgeAgentWorkflowFile + "/dispatches"
	_, err := call(ctx, http.MethodPost, path, dispatchOption{
		Ref:    forgeAgentHomeBranch,
		Inputs: dispatchInputs{Repo: repo, Issue: strconv.FormatInt(n, 10)},
	}, nil)
	if err != nil {
		return fmt.Errorf("starting %s's workflow on %s#%d: %w", home, repo, n, err)
	}
	return nil
}

// statefulRunnerName matches a StatefulSet runner pod's ordinal suffix.
var statefulRunnerName = regexp.MustCompile(`^-[0-9]+$`)

// registeredBy reports whether the forge's runner name is one of runner's
// pods: <runner>-<ordinal>.<namespace> for a StatefulSet, and an Ephemeral
// Runner's own names.
func registeredBy(runner *hyperv1.Runner, name string) bool {
	if ephemeralRegistration(runner, name) {
		return true
	}
	rest, ok := strings.CutSuffix(name, "."+runner.Namespace)
	if !ok {
		return false
	}
	rest, ok = strings.CutPrefix(rest, runner.Name)
	return ok && statefulRunnerName.MatchString(rest)
}

// scopedRunner is a runner as the forge lists it, with its labels and, on
// Forgejo, its scope.
type scopedRunner struct {
	Name string `json:"name"`
	// Labels are Gitea's objects or Forgejo's strings.
	Labels []json.RawMessage `json:"labels"`
	// OwnerID and RepoID are Forgejo's; both 0 is an instance-wide runner.
	OwnerID *int64 `json:"owner_id"`
	RepoID  *int64 `json:"repo_id"`
}

func (r scopedRunner) hasLabel(label string) bool {
	for _, raw := range r.Labels {
		var name string
		if json.Unmarshal(raw, &name) != nil {
			var obj struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &obj) != nil {
				continue
			}
			name = obj.Name
		}
		if n, _, _ := strings.Cut(name, ":"); strings.EqualFold(n, label) {
			return true
		}
	}
	return false
}

// listScopedRunners lists the runners registered in scope.
func listScopedRunners(ctx context.Context, call forgeCaller, scope runnerScope, forgejo bool) ([]scopedRunner, error) {
	path := scope.prefix() + "/actions/runners"
	if forgejo {
		var runners []scopedRunner
		_, err := call(ctx, http.MethodGet, path, nil, &runners)
		return runners, err
	}
	var all []scopedRunner
	for page := 1; ; page++ {
		var out struct {
			Runners    []scopedRunner `json:"runners"`
			TotalCount int64          `json:"total_count"`
		}
		if _, err := call(ctx, http.MethodGet, fmt.Sprintf("%s?page=%d&limit=%d", path, page, giteaPageSize), nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Runners...)
		if len(out.Runners) == 0 || int64(len(all)) >= out.TotalCount {
			return all, nil
		}
	}
}

// runnerCheck is what unsandboxedRunners compares the forge's runners with.
type runnerCheck struct {
	org   string
	label string
	// own are the agent namespace's agent Runners registered to org; every
	// runner in org must be one of theirs.
	own []*hyperv1.Runner
	// sandboxes are every agent Runner: on Gitea, whose admin list doesn't
	// give a runner's scope, a runner one of them registered isn't
	// counted as instance-wide.
	sandboxes []*hyperv1.Runner
	forgejo   bool
}

// unsandboxedRunners returns the runners that could take the home
// repository's job outside the agent's sandbox: any in the agent's org that
// its Runners didn't register, and any instance-wide one with its label.
func unsandboxedRunners(ctx context.Context, call forgeCaller, c runnerCheck) ([]string, error) {
	var out []string
	add := func(name string) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	inOrg, err := listScopedRunners(ctx, call, runnerScope{org: c.org}, c.forgejo)
	if err != nil {
		return nil, fmt.Errorf("listing the runners of org %s: %w", c.org, err)
	}
	for _, r := range inOrg {
		if !slices.ContainsFunc(c.own, func(own *hyperv1.Runner) bool { return registeredBy(own, r.Name) }) {
			add(r.Name)
		}
	}
	all, err := listScopedRunners(ctx, call, runnerScope{}, c.forgejo)
	if err != nil {
		return nil, fmt.Errorf("listing the forge's instance-wide runners: %w", err)
	}
	for _, r := range all {
		if !r.hasLabel(c.label) {
			continue
		}
		if c.forgejo {
			if r.OwnerID != nil && *r.OwnerID == 0 && (r.RepoID == nil || *r.RepoID == 0) {
				add(r.Name)
			}
			continue
		}
		// Gitea lists every runner here; the org's were checked above.
		if slices.ContainsFunc(inOrg, func(o scopedRunner) bool { return o.Name == r.Name }) ||
			slices.ContainsFunc(c.sandboxes, func(s *hyperv1.Runner) bool { return registeredBy(s, r.Name) }) {
			continue
		}
		add(r.Name)
	}
	slices.Sort(out)
	return out, nil
}
