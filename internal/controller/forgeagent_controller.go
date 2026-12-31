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
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

const forgeAgentFinalizer = "forgeagent.hyperspike.io/finalizer"

// Reasons for a ForgeAgent's Ready condition.
const (
	reasonAgentUserNotFound     = "UserNotFound"
	reasonAgentOrgNotFound      = "OrgNotFound"
	reasonAgentRunnerNotFound   = "RunnerNotFound"
	reasonAgentUserNotBot       = "UserNotBot"
	reasonAgentTokenNotFound    = "TokenNotFound" // #nosec G101 -- a condition reason
	reasonAgentRunnerNotAgent   = "RunnerNotAgent"
	reasonAgentRunnerNotInOrg   = "RunnerNotInOrg"
	reasonAgentLabelInvalid     = "LabelInvalid"
	reasonAgentUserOtherForge   = "UserOnOtherForge"
	reasonAgentNotReady         = "NotReady"
	reasonAgentUnsandboxed      = "UnsandboxedRunners"
	reasonAgentHomeRepoNotReady = "HomeRepoNotReady"
	reasonAgentFailed           = "Failed"
)

// Reasons for one Repo in a ForgeAgent's status.repos, beside the
// admission reasons.
const (
	reasonAgentForkNameTaken  = "ForkNameTaken"
	reasonAgentForkHasOpenPRs = "ForkHasOpenPRs"
)

const (
	// forgeAgentPoll is how often an agent's repositories are read for
	// labelled issues: a forge has nothing to watch. The webhook, when on,
	// makes it sooner.
	forgeAgentPoll = time.Minute
	// forgeAgentDispatchesPerReconcile caps the tasks one reconcile starts,
	// so labelling many issues at once doesn't start as many pods.
	forgeAgentDispatchesPerReconcile = 5
	// forgeAgentIssueLabelledAnnotation is stamped on a ForgeAgent when a
	// repository webhook reports a labelled issue, to have it reconciled.
	forgeAgentIssueLabelledAnnotation = "hyperspike.io/issue-labelled"
)

// ForgeAgentReconciler reconciles ForgeAgents: the home repository, its
// workflow, the forks of the repositories that opt in, and the tasks it
// starts for their labelled issues.
type ForgeAgentReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	// WebhookURL is the operator's webhook server (--runner-webhook-url).
	// When set, each admitted repository gets a webhook that reports
	// labelled issues; otherwise they are only polled.
	WebhookURL string
}

// +kubebuilder:rbac:groups=hyperspike.io,resources=forgeagents,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=hyperspike.io,resources=forgeagents/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=hyperspike.io,resources=forgeagents/finalizers,verbs=update

// agentRefs are the objects a ForgeAgent names.
type agentRefs struct {
	org    *hyperv1.Org
	user   *hyperv1.User
	token  *hyperv1.AccessToken
	runner *hyperv1.Runner
	label  string
}

// agentRepo is a Repo that lists the agent.
type agentRepo struct {
	repo  *hyperv1.Repo
	owner string
	name  string
	entry hyperv1.ForgeAgentRepoStatus
}

func (a agentRepo) full() string { return a.owner + "/" + a.name }

// Reconcile keeps a ForgeAgent's home repository, workflow and forks, and
// starts a task for each labelled issue it hasn't taken. The status is built
// in memory and written once, at the end.
func (r *ForgeAgentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	agent := &hyperv1.ForgeAgent{}
	if err := r.Get(ctx, req.NamespacedName, agent); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if hagane, err := orgOnHagane(ctx, r.Client, &hyperv1.OrgRef{Name: agent.Spec.OrgRef.Name}, agent.Namespace); err != nil || hagane {
		if err != nil {
			return ctrl.Result{}, err
		}
		return refusedOnHagane(ctx, r.Client, agent, &agent.Status.Conditions, forgeAgentFinalizer,
			"A ForgeAgent", "Hagane has agents of its own: agent tasks, and outside agents through WAG")
	}
	before := agent.DeepCopy()
	res, err := r.reconcileAgent(ctx, agent)
	agent.Status.ObservedGeneration = agent.Generation
	changed := !equality.Semantic.DeepEqual(before.Status, agent.Status)
	return finishStatus(ctx, r.Client, agent, before, changed, res, err)
}

func (r *ForgeAgentReconciler) notReady(agent *hyperv1.ForgeAgent, reason, msg string) {
	markCondition(agent, &agent.Status.Conditions, conditionReady, metav1.ConditionFalse, reason, msg)
}

func (r *ForgeAgentReconciler) reconcileAgent(ctx context.Context, agent *hyperv1.ForgeAgent) (ctrl.Result, error) {
	if !agent.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, agent)
	}
	if !controllerutil.ContainsFinalizer(agent, forgeAgentFinalizer) {
		controllerutil.AddFinalizer(agent, forgeAgentFinalizer)
		if err := r.Update(ctx, agent); err != nil {
			return ctrl.Result{}, err
		}
	}

	refs, reason, msg, err := r.resolve(ctx, agent)
	if err != nil {
		return ctrl.Result{}, err
	}
	if reason != "" {
		// Each reference is watched; its change requeues the agent.
		r.notReady(agent, reason, msg)
		return ctrl.Result{}, nil
	}

	h, _, err := hclient.Build(ctx, r.Client, &refs.org.Spec.Instance, refs.org.Namespace)
	if err != nil {
		r.notReady(agent, reasonAgentFailed, err.Error())
		return ctrl.Result{}, err
	}
	call := callerFor(h)
	f, err := detectForge(h)
	if err != nil {
		r.notReady(agent, reasonAgentFailed, err.Error())
		return ctrl.Result{}, err
	}
	admin, err := adminLogin(ctx, call)
	if err != nil {
		r.notReady(agent, reasonAgentFailed, err.Error())
		return ctrl.Result{}, err
	}

	repos, err := r.listRepos(ctx, agent, refs)
	if err != nil {
		return ctrl.Result{}, err
	}
	var admitted []string
	for _, ar := range repos {
		if ar.entry.Reason == reasonAgentAdmitted {
			admitted = append(admitted, ar.full())
		}
	}

	home, ready, err := r.ensureHome(ctx, agent, refs, admin, admitted)
	if err != nil {
		r.notReady(agent, reasonAgentFailed, err.Error())
		return ctrl.Result{}, err
	}
	agent.Status.HomeRepo = home
	if !ready {
		// The home Repo is owned, so its becoming Ready requeues the agent.
		r.notReady(agent, reasonAgentHomeRepoNotReady, fmt.Sprintf("waiting for Repo %s, the home repository, to be Ready", homeRepoName(agent)))
		return ctrl.Result{}, nil
	}
	sha, wrote, err := ensureWorkflow(ctx, call, home, renderAgentWorkflow(refs.label))
	if err != nil {
		r.notReady(agent, reasonAgentFailed, err.Error())
		return ctrl.Result{}, err
	}
	if wrote && agent.Status.WorkflowSHA != "" {
		r.Recorder.Eventf(agent, nil, corev1.EventTypeWarning, "WorkflowRestored", "Reconcile",
			"%s in %s didn't match the operator's and was written again", forgeAgentWorkflowPath, home)
	}
	agent.Status.WorkflowSHA = sha

	secret, fresh, err := r.ensureWebhookSecret(ctx, agent)
	if err != nil {
		r.notReady(agent, reasonAgentFailed, err.Error())
		return ctrl.Result{}, err
	}
	repoErr := r.syncRepos(ctx, agent, call, refs, f, repos, secret, fresh)

	unsandboxed, err := r.checkRunners(ctx, agent, call, refs, f)
	if err != nil {
		r.notReady(agent, reasonAgentUnsandboxed, "can't tell whether other runners could take the agent's jobs: "+err.Error())
		return ctrl.Result{RequeueAfter: forgeAgentPoll}, repoErr
	}
	if len(unsandboxed) > 0 {
		names := unsandboxed
		if len(names) > 5 {
			names = append(names[:5:5], fmt.Sprintf("and %d more", len(unsandboxed)-5))
		}
		r.notReady(agent, reasonAgentUnsandboxed, fmt.Sprintf(
			"runners outside the agent's sandbox could take its jobs: %s; register them elsewhere, or give the agent a label of its own",
			strings.Join(names, ", ")))
		// Runners register and go away without an event to watch.
		return ctrl.Result{RequeueAfter: forgeAgentPoll}, repoErr
	}
	if repoErr != nil {
		r.notReady(agent, reasonAgentFailed, repoErr.Error())
		return ctrl.Result{}, repoErr
	}

	markCondition(agent, &agent.Status.Conditions, conditionReady, metav1.ConditionTrue, reasonSynced,
		fmt.Sprintf("taking issues from %d repositories", len(admitted)))
	if err := r.dispatchIssues(ctx, agent, call, home, repos); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: forgeAgentPoll}, nil
}

// resolve reads the agent's Org, User, token and Runner, and checks they
// make a sandbox. reason is set when they don't yet.
func (r *ForgeAgentReconciler) resolve(ctx context.Context, agent *hyperv1.ForgeAgent) (*agentRefs, string, string, error) {
	refs := &agentRefs{org: &hyperv1.Org{}, user: &hyperv1.User{}, runner: &hyperv1.Runner{}}
	get := func(name string, obj client.Object, reason string) (string, string, error) {
		err := r.Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: name}, obj)
		if apierrors.IsNotFound(err) {
			return reason, fmt.Sprintf("%s %s doesn't exist in namespace %s", strings.TrimSuffix(reason, "NotFound"), name, agent.Namespace), nil
		}
		return "", "", err
	}
	for _, ref := range []struct {
		name   string
		obj    client.Object
		reason string
	}{
		{agent.Spec.OrgRef.Name, refs.org, reasonAgentOrgNotFound},
		{agent.Spec.UserRef.Name, refs.user, reasonAgentUserNotFound},
		{agent.Spec.RunnerRef.Name, refs.runner, reasonAgentRunnerNotFound},
	} {
		if reason, msg, err := get(ref.name, ref.obj, ref.reason); err != nil || reason != "" {
			return nil, reason, msg, err
		}
	}
	user, org, runner := refs.user, refs.org, refs.runner
	if !user.Spec.Bot {
		return nil, reasonAgentUserNotBot, fmt.Sprintf("User %s isn't a bot: set bot: true on a new User", user.Name), nil
	}
	for i := range user.Spec.Tokens {
		if user.Spec.Tokens[i].Name == agent.Spec.Token {
			refs.token = &user.Spec.Tokens[i]
		}
	}
	if refs.token == nil {
		return nil, reasonAgentTokenNotFound, fmt.Sprintf("User %s has no token %s in spec.tokens", user.Name, agent.Spec.Token), nil
	}
	if runner.Spec.Agent == nil {
		return nil, reasonAgentRunnerNotAgent, fmt.Sprintf("Runner %s has no spec.agent, so its jobs wouldn't be sandboxed", runner.Name), nil
	}
	if runner.Spec.Org == nil || runner.Spec.Org.Name != org.Name || refNamespace(runner.Spec.Org.Namespace, runner.Namespace) != org.Namespace {
		return nil, reasonAgentRunnerNotInOrg, fmt.Sprintf("Runner %s isn't registered to Org %s", runner.Name, org.Name), nil
	}
	refs.label = agentLabel(agent, runner)
	if !safeRunnerLabel.MatchString(refs.label) {
		return nil, reasonAgentLabelInvalid, fmt.Sprintf("the runner label %q can't be written into the workflow's runs-on; set spec.label", refs.label), nil
	}
	if instanceKey(user.Spec.Instance, user.Namespace) != instanceKey(org.Spec.Instance, org.Namespace) {
		return nil, reasonAgentUserOtherForge, fmt.Sprintf("User %s isn't on Org %s's forge", user.Name, org.Name), nil
	}
	if !org.Status.Provisioned || !user.Status.Provisioned || readyStatus(runner.Status.Conditions) != string(metav1.ConditionTrue) || runner.Status.URL == "" {
		return nil, reasonAgentNotReady, fmt.Sprintf("waiting for Org %s, User %s and Runner %s to be Ready", org.Name, user.Name, runner.Name), nil
	}
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: tokenSecretName(user, refs.token)}, secret)
	if apierrors.IsNotFound(err) {
		return nil, reasonAgentTokenNotFound, fmt.Sprintf("waiting for the token's Secret %s", tokenSecretName(user, refs.token)), nil
	}
	if err != nil {
		return nil, "", "", err
	}
	return refs, "", "", nil
}

// listRepos reads the Repos that list the agent and decides whether it
// serves each.
func (r *ForgeAgentReconciler) listRepos(ctx context.Context, agent *hyperv1.ForgeAgent, refs *agentRefs) ([]agentRepo, error) {
	key := client.ObjectKeyFromObject(agent)
	listing, err := reposListing(ctx, r.Client, key)
	if err != nil {
		return nil, err
	}
	instance := instanceKey(refs.user.Spec.Instance, refs.user.Namespace)
	var out []agentRepo
	for _, repo := range listing {
		if !repo.DeletionTimestamp.IsZero() {
			continue
		}
		ar := agentRepo{repo: repo, entry: hyperv1.ForgeAgentRepoStatus{Namespace: repo.Namespace, Name: repo.Name}}
		owner, err := repoOwnerName(ctx, r.Client, repo)
		switch {
		case errors.Is(err, errOwnerNotFound):
			ar.entry.Reason, ar.entry.Message = reasonAgentRepoPending, err.Error()
			out = append(out, ar)
			continue
		case err != nil:
			return nil, err
		}
		ar.owner, ar.name = owner.name, repo.GiteaName()
		ar.entry.Repository = ar.full()
		a, err := admitAgent(ctx, r.Client, repo, key, owner.instance)
		if err != nil {
			return nil, err
		}
		ar.entry.Reason, ar.entry.Message = a.reason, a.msg
		if a.admitted() && owner.instance != instance {
			ar.entry.Reason, ar.entry.Message = reasonAgentOtherForge, "the repository is on another forge than the agent"
		}
		if ar.entry.Reason == reasonAgentAdmitted && !repo.Status.Provisioned {
			ar.entry.Reason, ar.entry.Message = reasonAgentRepoPending, "waiting for the repository to be created"
		}
		if ar.entry.Reason == reasonAgentAdmitted {
			ar.entry.Message = ""
		}
		out = append(out, ar)
	}
	slices.SortFunc(out, func(a, b agentRepo) int {
		return strings.Compare(a.entry.Namespace+"/"+a.entry.Name, b.entry.Namespace+"/"+b.entry.Name)
	})
	return out, nil
}

// repoOwnerName resolves the forge account that owns repo, without a
// client.
func repoOwnerName(ctx context.Context, c client.Client, repo *hyperv1.Repo) (repoOwner, error) {
	switch {
	case repo.Spec.Org != nil:
		o := &hyperv1.Org{}
		if err := c.Get(ctx, types.NamespacedName{Name: repo.Spec.Org.Name, Namespace: refNamespace(repo.Spec.Org.Namespace, repo.Namespace)}, o); err != nil {
			return repoOwner{}, ownerGetError(err)
		}
		return repoOwner{name: o.GiteaName(), instance: instanceKey(o.Spec.Instance, o.Namespace)}, nil
	case repo.Spec.User != nil:
		u := &hyperv1.User{}
		if err := c.Get(ctx, types.NamespacedName{Name: repo.Spec.User.Name, Namespace: refNamespace(repo.Spec.User.Namespace, repo.Namespace)}, u); err != nil {
			return repoOwner{}, ownerGetError(err)
		}
		return repoOwner{name: u.Name, isUser: true, instance: instanceKey(u.Spec.Instance, u.Namespace)}, nil
	}
	return repoOwner{}, fmt.Errorf("%w: Repo %s has no owner", errOwnerNotFound, repo.Name)
}

// ensureHome keeps the Repo of the agent's home repository, and reports
// the repository's owner/name and whether the Repo is Ready.
func (r *ForgeAgentReconciler) ensureHome(ctx context.Context, agent *hyperv1.ForgeAgent, refs *agentRefs,
	admin string, repos []string) (string, bool, error) {
	spec, err := homeRepoSpec(agent, refs, admin, repos)
	if err != nil {
		return "", false, err
	}
	home := &hyperv1.Repo{ObjectMeta: metav1.ObjectMeta{Name: homeRepoName(agent), Namespace: agent.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, home, func() error {
		if home.Labels == nil {
			home.Labels = map[string]string{}
		}
		home.Labels[forgeAgentLabel] = agent.Name
		home.Spec = spec
		return controllerutil.SetControllerReference(agent, home, r.Scheme)
	}); err != nil {
		return "", false, fmt.Errorf("the home Repo %s: %w", home.Name, err)
	}
	full := refs.org.GiteaName() + "/" + agent.HomeRepoName()
	cond := meta.FindStatusCondition(home.Status.Conditions, conditionReady)
	ready := cond != nil && cond.Status == metav1.ConditionTrue && cond.ObservedGeneration == home.Generation
	return full, ready, nil
}

// forgeAgentLabel marks the objects the operator makes for a ForgeAgent.
const forgeAgentLabel = "hyperspike.io/forgeagent"

// syncRepos gives each admitted repository its fork and webhook, and
// releases the ones that no longer opt in.
func (r *ForgeAgentReconciler) syncRepos(ctx context.Context, agent *hyperv1.ForgeAgent, call forgeCaller,
	refs *agentRefs, f forgeInfo, repos []agentRepo, secret string, fresh bool) error {
	org, bot := refs.org.GiteaName(), refs.user.Name
	var errs []error
	previous := agent.Status.Repos
	var next []hyperv1.ForgeAgentRepoStatus
	for i := range repos {
		ar := &repos[i]
		old := findAgentRepo(previous, ar.entry.Namespace, ar.entry.Name)
		if ar.entry.Reason != reasonAgentAdmitted {
			if old != nil && old.Fork != "" {
				// Admitted before: let go of the fork and webhook.
				if kept, err := r.release(ctx, agent, call, *old); err != nil {
					errs = append(errs, err)
					ar.entry.Fork, ar.entry.WebhookID = old.Fork, old.WebhookID
				} else if kept {
					ar.entry.Fork, ar.entry.Reason = old.Fork, reasonAgentForkHasOpenPRs
					ar.entry.Message = "the Repo no longer opts in, and the fork is kept until its open pull requests close"
				}
			}
			next = append(next, ar.entry)
			continue
		}
		fork, err := ensureFork(ctx, call, org, ar.owner, ar.name, bot)
		ar.entry.Fork = fork
		var taken errForkNameTaken
		switch {
		case errors.As(err, &taken):
			ar.entry.Reason, ar.entry.Message, ar.entry.Fork = reasonAgentForkNameTaken, err.Error(), ""
		case err != nil:
			errs = append(errs, err)
		}
		if old != nil {
			ar.entry.WebhookID = old.WebhookID
		}
		if ar.entry.Reason == reasonAgentAdmitted {
			r.syncRepoWebhook(ctx, agent, call, f, ar, secret, fresh)
		}
		next = append(next, ar.entry)
	}
	// Repos that no longer list the agent, or are gone.
	for _, old := range previous {
		if slices.ContainsFunc(next, func(e hyperv1.ForgeAgentRepoStatus) bool {
			return e.Namespace == old.Namespace && e.Name == old.Name
		}) || old.Fork == "" {
			continue
		}
		kept, err := r.release(ctx, agent, call, old)
		if err != nil {
			errs = append(errs, err)
			next = append(next, old)
			continue
		}
		if kept {
			old.Reason = reasonAgentForkHasOpenPRs
			old.Message = "the Repo no longer opts in, and the fork is kept until its open pull requests close"
			old.WebhookID = 0
			next = append(next, old)
		}
	}
	slices.SortFunc(next, func(a, b hyperv1.ForgeAgentRepoStatus) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	agent.Status.Repos = next
	return errors.Join(errs...)
}

func findAgentRepo(list []hyperv1.ForgeAgentRepoStatus, ns, name string) *hyperv1.ForgeAgentRepoStatus {
	for i := range list {
		if list[i].Namespace == ns && list[i].Name == name {
			return &list[i]
		}
	}
	return nil
}

// release removes a repository's webhook and deletes the agent's fork of
// it, unless a pull request from the fork is open; kept reports that the
// fork stays.
func (r *ForgeAgentReconciler) release(ctx context.Context, agent *hyperv1.ForgeAgent, call forgeCaller,
	e hyperv1.ForgeAgentRepoStatus) (kept bool, err error) {
	owner, name, _ := strings.Cut(e.Repository, "/")
	if e.WebhookID != 0 && owner != "" {
		if err := deleteRepoHook(ctx, call, owner, name, e.WebhookID); err != nil {
			return true, err
		}
	}
	kept, err = deleteForkUnlessOpen(ctx, call, owner, name, e.Fork)
	if err == nil && !kept {
		r.Recorder.Eventf(agent, nil, corev1.EventTypeNormal, "ForkDeleted", "Reconcile",
			"deleted %s: Repo %s/%s no longer opts in", e.Fork, e.Namespace, e.Name)
	}
	return kept, err
}

// checkRunners lists the runners that could take the home repository's
// job outside the agent's sandbox.
func (r *ForgeAgentReconciler) checkRunners(ctx context.Context, agent *hyperv1.ForgeAgent, call forgeCaller,
	refs *agentRefs, f forgeInfo) ([]string, error) {
	list := &hyperv1.RunnerList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	check := runnerCheck{org: refs.org.GiteaName(), label: refs.label, forgejo: f.forgejo}
	for i := range list.Items {
		runner := &list.Items[i]
		if runner.Spec.Agent == nil {
			continue
		}
		check.sandboxes = append(check.sandboxes, runner)
		if runner.Namespace == agent.Namespace && runner.Spec.Org != nil && runner.Spec.Org.Name == refs.org.Name &&
			refNamespace(runner.Spec.Org.Namespace, runner.Namespace) == refs.org.Namespace {
			check.own = append(check.own, runner)
		}
	}
	return unsandboxedRunners(ctx, call, check)
}

// dispatchIssues claims and starts a task for each labelled issue in the
// admitted repositories that the agent hasn't taken, oldest first, up to
// forgeAgentDispatchesPerReconcile.
func (r *ForgeAgentReconciler) dispatchIssues(ctx context.Context, agent *hyperv1.ForgeAgent, call forgeCaller,
	home string, repos []agentRepo) error {
	logger := log.FromContext(ctx)
	started := 0
	for _, ar := range repos {
		if ar.entry.Reason != reasonAgentAdmitted || ar.entry.Fork == "" {
			continue
		}
		var issues []int64
		for _, t := range agent.Spec.Triggers {
			n, err := labelledIssues(ctx, call, ar.owner, ar.name, t.IssueLabel)
			if err != nil {
				return err
			}
			issues = append(issues, n...)
		}
		slices.Sort(issues)
		issues = slices.Compact(issues)
		if len(issues) == 0 {
			continue
		}
		forkOwner, forkRepo, _ := strings.Cut(ar.entry.Fork, "/")
		fork, _, err := getRepo(ctx, call, forkOwner, forkRepo)
		if err != nil {
			return err
		}
		for _, n := range issues {
			if started >= forgeAgentDispatchesPerReconcile {
				return nil
			}
			taken, err := claimed(ctx, call, ar.entry.Fork, n)
			if err != nil {
				return err
			}
			if taken {
				continue
			}
			ok, err := claim(ctx, call, ar.entry.Fork, fork.DefaultBranch, n)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if err := dispatch(ctx, call, home, ar.full(), n); err != nil {
				// Without the run, the claim would keep the issue from
				// ever being worked on.
				if uerr := unclaim(ctx, call, ar.entry.Fork, n); uerr != nil {
					logger.Error(uerr, "releasing the claim on an issue whose task didn't start", "repository", ar.full(), "issue", n)
				}
				return err
			}
			started++
			agent.Status.Dispatched++
			agent.Status.LastDispatchTime = new(metav1.Now())
			r.Recorder.Eventf(agent, nil, corev1.EventTypeNormal, "TaskStarted", "Dispatch",
				"started the agent on %s#%d", ar.full(), n)
		}
	}
	return nil
}

// finalize lets go of every repository and removes the finalizer. The home
// repository goes with its Repo, which the agent owns.
func (r *ForgeAgentReconciler) finalize(ctx context.Context, agent *hyperv1.ForgeAgent) error {
	if !controllerutil.ContainsFinalizer(agent, forgeAgentFinalizer) {
		return nil
	}
	var call forgeCaller
	org := &hyperv1.Org{}
	err := r.Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: agent.Spec.OrgRef.Name}, org)
	if err == nil {
		if h, _, berr := hclient.Build(ctx, r.Client, &org.Spec.Instance, org.Namespace); berr == nil {
			call = callerFor(h)
		}
	}
	if call != nil {
		var errs []error
		for _, e := range agent.Status.Repos {
			if e.Fork == "" {
				continue
			}
			kept, err := r.release(ctx, agent, call, e)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if kept {
				r.Recorder.Eventf(agent, nil, corev1.EventTypeWarning, "ForkKept", "Delete",
					"left %s in the forge: pull requests from it are open", e.Fork)
			}
		}
		if err := errors.Join(errs...); err != nil {
			return err
		}
	}
	// With no forge left to reach, there is nothing to clean up in it.
	controllerutil.RemoveFinalizer(agent, forgeAgentFinalizer)
	return r.Update(ctx, agent)
}

// reposForAgent maps a ForgeAgent to the Repos that list it.
func reposForAgent(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		listing, err := reposListing(ctx, c, client.ObjectKeyFromObject(obj))
		if err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0, len(listing))
		for _, repo := range listing {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(repo)})
		}
		return out
	})
}

// agentsForRepo maps a Repo to the ForgeAgents it lists, and to the ones
// whose status still names it.
func agentsForRepo(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		repo, ok := obj.(*hyperv1.Repo)
		if !ok {
			return nil
		}
		var out []reconcile.Request
		for _, k := range repoAgentKeys(repo) {
			out = append(out, reconcile.Request{NamespacedName: k})
		}
		agents := &hyperv1.ForgeAgentList{}
		if err := c.List(ctx, agents); err == nil {
			for i := range agents.Items {
				if findAgentRepo(agents.Items[i].Status.Repos, repo.Namespace, repo.Name) != nil {
					out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&agents.Items[i])})
				}
			}
		}
		return out
	})
}

// agentsReferencing maps an Org, User or Runner to the ForgeAgents in its
// namespace that name it.
func agentsReferencing(c client.Client, names func(*hyperv1.ForgeAgent) []string) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		agents := &hyperv1.ForgeAgentList{}
		if err := c.List(ctx, agents, client.InNamespace(obj.GetNamespace())); err != nil {
			return nil
		}
		var out []reconcile.Request
		for i := range agents.Items {
			if slices.Contains(names(&agents.Items[i]), obj.GetName()) {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&agents.Items[i])})
			}
		}
		return out
	})
}

// agentsForTokenSecret maps a User's token Secret to the ForgeAgents in its
// namespace that use it.
func agentsForTokenSecret(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		agents := &hyperv1.ForgeAgentList{}
		if err := c.List(ctx, agents, client.InNamespace(obj.GetNamespace())); err != nil {
			return nil
		}
		var out []reconcile.Request
		for i := range agents.Items {
			a := &agents.Items[i]
			user := &hyperv1.User{}
			if c.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: a.Spec.UserRef.Name}, user) != nil {
				continue
			}
			for j := range user.Spec.Tokens {
				t := &user.Spec.Tokens[j]
				if t.Name == a.Spec.Token && tokenSecretName(user, t) == obj.GetName() {
					out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(a)})
				}
			}
		}
		return out
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *ForgeAgentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		For(&hyperv1.ForgeAgent{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Owns(&hyperv1.Repo{}, readinessChanged).
		Watches(&hyperv1.Repo{}, agentsForRepo(c)).
		Watches(&hyperv1.Org{}, agentsReferencing(c, func(a *hyperv1.ForgeAgent) []string { return []string{a.Spec.OrgRef.Name} }), readinessChanged).
		Watches(&hyperv1.User{}, agentsReferencing(c, func(a *hyperv1.ForgeAgent) []string { return []string{a.Spec.UserRef.Name} }), readinessChanged).
		Watches(&hyperv1.Runner{}, agentsReferencing(c, func(a *hyperv1.ForgeAgent) []string { return []string{a.Spec.RunnerRef.Name} }), readinessChanged).
		Watches(&corev1.Secret{}, agentsForTokenSecret(c), builder.WithPredicates(predicate.Funcs{
			// The token's Secret appearing or going away; its content goes
			// to the home Repo, whose own watch picks up a rotation.
			UpdateFunc: func(event.UpdateEvent) bool { return false },
		})).
		Complete(r)
}
