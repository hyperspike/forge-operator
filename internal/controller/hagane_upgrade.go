package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// An upgrade (docs/design/hagane.md, Upgrades): the new image's `hagane
// upgrade check` says how, and the steps follow it. Every step is a Job
// named for the target, so a restarted operator carries on where it was.

const (
	conditionUpgrading      = "Upgrading"
	conditionUpgradeBlocked = "UpgradeBlocked"

	stepChecking          = "Checking"
	stepBlocked           = "Blocked"
	stepMaintenanceNeeded = "MaintenanceNeeded"
	stepGitdb             = "Gitdb"
	stepDraining          = "Draining"
	stepMigrating         = "Migrating"
	stepRolling           = "Rolling"
	stepEnding            = "Ending"

	planOnline      = "online"
	planMaintenance = "maintenance"
	planBlocked     = "blocked"

	reasonUpgradeFailed = "Failed"
	reasonCheckFailed   = "CheckFailed"

	// allowMaintenanceAnnotation names the target image a maintenance
	// window may be run for, with spec.upgrade.maintenance Deny.
	allowMaintenanceAnnotation = "hyperspike.io/allow-maintenance"

	upgradeComponent = "hagane-upgrade"
	checkContainer   = "check"

	// recheckBlocked is how often a blocked upgrade is checked again: some
	// blocks (a backup cut, work in flight) clear by themselves.
	recheckBlocked = 10 * time.Minute
	// maxCheckResults bounds status.upgrade.results; maxCheckDetail each one.
	maxCheckResults = 32
	maxCheckDetail  = 512
)

// UpgradeCheckReader reads a finished check Job: the check container's
// exit code and what it printed. done is false while it hasn't finished.
type UpgradeCheckReader interface {
	CheckResult(ctx context.Context, job *batchv1.Job) (exit int32, output []byte, done bool, err error)
}

// PodStatusCheckReader reads the check from its pod's status: the exit
// code, and the summary `hagane upgrade check --summary-file
// /dev/termination-log` writes as its termination message (at most 4 KiB).
// With FallbackToLogsOnError, a check that wrote none leaves its log's tail
// there instead. No pod log is read.
type PodStatusCheckReader struct {
	Client client.Client
}

// CheckResult implements UpgradeCheckReader.
func (p PodStatusCheckReader) CheckResult(ctx context.Context, job *batchv1.Job) (int32, []byte, bool, error) {
	pods := &corev1.PodList{}
	if err := p.Client.List(ctx, pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return 0, nil, false, err
	}
	for i := range pods.Items {
		for _, cs := range pods.Items[i].Status.ContainerStatuses {
			if cs.Name == checkContainer && cs.State.Terminated != nil {
				return cs.State.Terminated.ExitCode, []byte(cs.State.Terminated.Message), true, nil
			}
		}
	}
	return 0, nil, false, nil
}

// checkReport is the summary `hagane upgrade check --summary-file` writes
// (internal/upgrade.Summary in Hagane): the release, the plan, and the
// results that didn't pass, blocks first; omitted counts those cut to fit.
type checkReport struct {
	Release string        `json:"release"`
	Plan    string        `json:"plan"`
	Results []checkResult `json:"results"`
	Omitted int           `json:"omitted,omitempty"`
}

type checkResult struct {
	Check  string `json:"check"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// parseCheck reads the check's summary, its termination message, and
// checks the plan against the exit code (0 online, 10 maintenance, 1
// blocked). A message that isn't one (the log's tail, from
// FallbackToLogsOnError) is no report.
func parseCheck(exit int32, out []byte) (*checkReport, error) {
	r := &checkReport{}
	trimmed := bytes.TrimSpace(out)
	if !bytes.HasPrefix(trimmed, []byte("{")) || json.Unmarshal(trimmed, r) != nil || r.Plan == "" {
		return nil, errors.New("the check wrote no summary")
	}
	want := map[string]int32{planOnline: 0, planMaintenance: 10, planBlocked: 1}
	code, ok := want[r.Plan]
	if !ok {
		return nil, fmt.Errorf("the check's summary has plan %q", r.Plan)
	}
	if code != exit {
		return nil, fmt.Errorf("the check said %s but exited %d", r.Plan, exit)
	}
	return r, nil
}

// statusResults are the report's results for status: blocks, then warns,
// then passes, bounded.
func statusResults(r *checkReport) []hyperv1.HaganeCheckResult {
	rank := map[string]int{"block": 0, "warn": 1, "pass": 2}
	res := slices.Clone(r.Results)
	slices.SortStableFunc(res, func(a, b checkResult) int { return rank[a.Status] - rank[b.Status] })
	var out []hyperv1.HaganeCheckResult
	for _, c := range res {
		if len(out) == maxCheckResults {
			break
		}
		if _, ok := rank[c.Status]; !ok {
			continue
		}
		out = append(out, hyperv1.HaganeCheckResult{Check: truncate(c.Check, 128), Status: c.Status, Detail: truncate(c.Detail, maxCheckDetail)})
	}
	if r.Omitted > 0 && len(out) < maxCheckResults {
		out = append(out, hyperv1.HaganeCheckResult{Check: "upgrade check", Status: "warn",
			Detail: fmt.Sprintf("%d more results didn't fit the summary; the check's log has them all", r.Omitted)})
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}

// blockedDetail is what blocks, for the condition's message.
func blockedDetail(results []hyperv1.HaganeCheckResult) string {
	var b []string
	for _, r := range results {
		if r.Status == "block" {
			b = append(b, r.Check+": "+r.Detail)
		}
	}
	if len(b) == 0 {
		return "the upgrade check blocked it"
	}
	return strings.Join(b, "; ")
}

// haganeUpgradeJob is a Job of the upgrade to u's target.
func haganeUpgradeJob(h *hyperv1.Hagane, u *hyperv1.HaganeUpgradeStatus, step string) string {
	return h.Name + "-upgrade-" + step + "-" + haganeVersionSuffix(u.To+"|"+u.GitdbTo)
}

// checkJobName is the attempt'th check of u's target.
func checkJobName(h *hyperv1.Hagane, u *hyperv1.HaganeUpgradeStatus) string {
	return fmt.Sprintf("%s-%d", haganeUpgradeJob(h, u, "check"), u.Attempt)
}

// haganeCommandJob runs hagane with args in image, with the install's
// whole configuration: the server's pod, without its ports and probes.
func haganeCommandJob(h *hyperv1.Hagane, image, container string, args ...string) batchv1.JobSpec {
	pod := haganeServerPod(h, "")
	pod.Labels = haganeSelector(h, upgradeComponent)
	delete(pod.Annotations, haganeConfigHash)
	c := &pod.Spec.Containers[0]
	c.Name, c.Image, c.Args = container, image, args
	c.Ports, c.ReadinessProbe, c.LivenessProbe = nil, nil, nil
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	return batchv1.JobSpec{BackoffLimit: new(int32(0)), Template: pod}
}

// heldSpec is the spec that keeps what runs: the running image, and the
// running gitdb unless gitdb may move.
func holdSpec(h *hyperv1.Hagane, gitdbToo bool) {
	h.Spec.Image, h.Spec.Version = h.Status.Image, h.Status.Version
	if gitdbToo && h.Status.GitdbVersion != "" {
		h.Spec.Gitdb.Version = h.Status.GitdbVersion
	}
}

// beginUpgrade runs before the install's reconcile. It sees whether an
// upgrade is wanted, runs the steps that come before Hagane's migration
// (the check, gitdb's turn, the drain), and until then holds the spec in
// memory to what runs. stop says the install's reconcile shouldn't carry
// on this time round.
func (r *HaganeReconciler) beginUpgrade(ctx context.Context, h *hyperv1.Hagane) (ctrl.Result, error) {
	want, wantGitdb := haganeImage(h), h.Spec.Gitdb.Version
	running := h.Status.Image
	if running == "" {
		// The first install: nothing runs to upgrade from.
		return ctrl.Result{}, nil
	}
	gitdbSame := h.Status.GitdbVersion == "" || h.Status.GitdbVersion == wantGitdb
	u := h.Status.Upgrade
	if want == running && gitdbSame {
		return ctrl.Result{}, r.abandonUpgrade(ctx, h)
	}
	if u == nil || u.To != want || u.GitdbTo != wantGitdb {
		prev := u
		u = &hyperv1.HaganeUpgradeStatus{From: running, To: want, GitdbFrom: h.Status.GitdbVersion, GitdbTo: wantGitdb,
			Step: stepChecking, Attempt: 1, StartedAt: new(metav1.Now())}
		if prev != nil {
			// A new target while a window is on keeps it on, to be ended
			// by this upgrade.
			u.MaintenanceOn = prev.MaintenanceOn
			if err := r.deleteUpgradeJobs(ctx, h, ""); err != nil {
				return ctrl.Result{}, err
			}
		}
		h.Status.Upgrade = u
		r.Recorder.Eventf(h, nil, corev1.EventTypeNormal, "UpgradeStarted", conditionUpgrading,
			"upgrading from %s to %s", running, want)
	}
	switch u.Step {
	case stepChecking, stepBlocked, stepMaintenanceNeeded:
		holdSpec(h, true)
		return r.upgradeCheck(ctx, h, u, want)
	case stepGitdb:
		holdSpec(h, false)
	case stepDraining:
		holdSpec(h, false)
		return r.upgradeDrain(ctx, h, u)
	}
	return ctrl.Result{}, nil
}

// upgradeCheck runs the check, and acts on its plan.
func (r *HaganeReconciler) upgradeCheck(ctx context.Context, h *hyperv1.Hagane, u *hyperv1.HaganeUpgradeStatus,
	want string) (ctrl.Result, error) {
	switch u.Step {
	case stepBlocked, stepMaintenanceNeeded:
		changed := h.Generation != u.CheckedGeneration
		due := u.CheckedAt == nil || time.Since(u.CheckedAt.Time) >= recheckBlocked
		if u.Step == stepMaintenanceNeeded && h.Annotations[allowMaintenanceAnnotation] == want && !changed {
			r.nextAfterCheck(h, u)
			return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // the next step, at once
		}
		if !changed && (!due || u.Step == stepMaintenanceNeeded) {
			if u.Step == stepBlocked {
				return ctrl.Result{RequeueAfter: time.Until(u.CheckedAt.Add(recheckBlocked))}, nil
			}
			return ctrl.Result{}, nil
		}
		u.Attempt++
		u.Step = stepChecking
		// Each attempt has its own Job; the last one's goes.
		if err := r.deleteUpgradeJobs(ctx, h, ""); err != nil {
			return ctrl.Result{}, err
		}
	}
	name := checkJobName(h, u)
	state, err := r.runJob(ctx, h, name, upgradeComponent,
		haganeCheckJob(h, want))
	if err != nil {
		return ctrl.Result{}, err
	}
	if state == jobRunning {
		r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepChecking, "running the upgrade check of "+want+" ("+name+")")
		return ctrl.Result{}, nil
	}
	job := &batchv1.Job{}
	if err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: h.Namespace}, job); err != nil {
		return ctrl.Result{}, err
	}
	if why := job.Annotations[jobStuckAnnotation]; why != "" {
		// Its pod never started, so there is no report: blocked, and
		// checked again as a block is.
		u.CheckedGeneration, u.CheckedAt = h.Generation, new(metav1.Now())
		u.Plan, u.Step = planBlocked, stepBlocked
		u.Results = []hyperv1.HaganeCheckResult{{Check: "upgrade check", Status: "block",
			Detail: truncate("the check's Job "+name+" never ran: "+why, maxCheckDetail)}}
		r.blocked(h, reasonCheckFailed, "the upgrade check of "+want+" didn't run: "+why)
		return ctrl.Result{RequeueAfter: recheckBlocked}, nil
	}
	exit, out, done, err := r.checkReader().CheckResult(ctx, job)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		// The Job finished before its pod's status says so; the pod's
		// update brings another reconcile soon.
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if err := r.deleteUpgradeJobs(ctx, h, name); err != nil {
		return ctrl.Result{}, err
	}
	u.CheckedGeneration, u.CheckedAt = h.Generation, new(metav1.Now())
	report, perr := parseCheck(exit, out)
	if perr != nil {
		u.Plan, u.Step = planBlocked, stepBlocked
		u.Results = []hyperv1.HaganeCheckResult{{Check: "upgrade check", Status: "block",
			Detail: truncate(fmt.Sprintf("%v (exit %d): %s", perr, exit, lastLines(out, 5)), maxCheckDetail)}}
		r.blocked(h, reasonCheckFailed, "the upgrade check of "+want+" didn't report: "+u.Results[0].Detail)
		return ctrl.Result{RequeueAfter: recheckBlocked}, nil
	}
	u.Plan, u.Results = report.Plan, statusResults(report)
	switch {
	case report.Plan == planBlocked:
		u.Step = stepBlocked
		r.blocked(h, stepBlocked, "the upgrade to "+want+" is blocked: "+blockedDetail(u.Results))
		return ctrl.Result{RequeueAfter: recheckBlocked}, nil
	case report.Plan == planMaintenance && h.Spec.Upgrade.Maintenance == "Deny" &&
		h.Annotations[allowMaintenanceAnnotation] != want:
		u.Step = stepMaintenanceNeeded
		r.blocked(h, stepMaintenanceNeeded, fmt.Sprintf("the upgrade to %s needs a maintenance window, which spec.upgrade.maintenance "+
			"denies: annotate the Hagane %s=%s to allow it", want, allowMaintenanceAnnotation, want))
		return ctrl.Result{}, nil
	}
	r.nextAfterCheck(h, u)
	return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // the next step, at once
}

// haganeCheckJob is the check, with the new image.
func haganeCheckJob(h *hyperv1.Hagane, image string) batchv1.JobSpec {
	// The full report goes to the log, for people; the summary to the
	// termination message, for the operator.
	args := []string{"upgrade", "check", "--json", "--summary-file", corev1.TerminationMessagePathDefault}
	if h.Spec.Upgrade.AllowNoBackup {
		args = append(args, "--allow-no-backup")
	}
	spec := haganeCommandJob(h, image, checkContainer, args...)
	for i := range spec.Template.Spec.Containers {
		spec.Template.Spec.Containers[i].TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	}
	return spec
}

// blocked marks the upgrade blocked, with a Warning event when it becomes so.
func (r *HaganeReconciler) blocked(h *hyperv1.Hagane, reason, msg string) {
	prev := meta.FindStatusCondition(h.Status.Conditions, conditionUpgradeBlocked)
	if prev == nil || prev.Status != metav1.ConditionTrue || prev.Reason != reason {
		r.Recorder.Eventf(h, nil, corev1.EventTypeWarning, reason, conditionUpgradeBlocked, "%s", msg)
	}
	markCondition(h, &h.Status.Conditions, conditionUpgradeBlocked, metav1.ConditionTrue, reason, msg)
	markCondition(h, &h.Status.Conditions, conditionUpgrading, metav1.ConditionFalse, reason,
		"the running release "+h.Status.Image+" stays")
}

// nextAfterCheck goes on from an accepted check: gitdb first if its
// release changes, then the drain if the plan needs it, then Hagane.
func (r *HaganeReconciler) nextAfterCheck(h *hyperv1.Hagane, u *hyperv1.HaganeUpgradeStatus) {
	markCondition(h, &h.Status.Conditions, conditionUpgradeBlocked, metav1.ConditionFalse, "Accepted",
		"the upgrade check's plan is "+u.Plan)
	switch {
	case u.GitdbTo != u.GitdbFrom && u.GitdbFrom != "":
		u.Step = stepGitdb
	case u.Plan == planMaintenance && !u.MaintenanceOn:
		u.Step = stepDraining
	default:
		u.Step = stepMigrating
	}
	// The hold was set for the check; this reconcile goes on held, and the
	// next one runs the step.
}

// upgradeDrain turns maintenance on with the running image, and waits
// until the install is read-only.
func (r *HaganeReconciler) upgradeDrain(ctx context.Context, h *hyperv1.Hagane, u *hyperv1.HaganeUpgradeStatus) (ctrl.Result, error) {
	drain := 10 * time.Minute
	if d := h.Spec.Upgrade.DrainSeconds; d != nil {
		drain = time.Duration(*d) * time.Second
	}
	name := haganeUpgradeJob(h, u, "maintenance-on")
	state, err := r.runJob(ctx, h, name, upgradeComponent, haganeCommandJob(h, u.From, "maintenance",
		"maintenance", "on", "--drain", drain.String(), "--reason", "upgrade to "+u.To, "--wait"))
	if err != nil {
		return ctrl.Result{}, err
	}
	switch state {
	case jobRunning:
		r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepDraining,
			"draining for the upgrade to "+u.To+": writes are refused, running Actions jobs finish ("+name+")")
	case jobFailed:
		r.failed(ctx, h, u, name)
	default:
		u.MaintenanceOn = true
		u.Step = stepMigrating
		r.mark(h, conditionUpgrading, metav1.ConditionTrue, "ReadOnly", "read-only; migrating for "+u.To)
		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // the migration, at once
	}
	return ctrl.Result{}, nil
}

// failed stops the upgrade on the Job name.
func (r *HaganeReconciler) failed(ctx context.Context, h *hyperv1.Hagane, u *hyperv1.HaganeUpgradeStatus, name string) {
	msg := fmt.Sprintf("the upgrade to %s stopped at %s: the Job %s failed%s; see its log, and delete it to retry", u.To, u.Step, name,
		r.jobStuckDetail(ctx, h, name))
	if u.MaintenanceOn {
		msg += ". The install stays in maintenance"
	}
	r.mark(h, conditionUpgrading, metav1.ConditionTrue, reasonUpgradeFailed, msg)
}

// finishUpgrade runs after the install's reconcile: gitdb's turn ending,
// Hagane's migration and roll (which that reconcile does, on the new
// spec), the end of the window, and done.
func (r *HaganeReconciler) finishUpgrade(ctx context.Context, h *hyperv1.Hagane) (ctrl.Result, error) {
	u := h.Status.Upgrade
	if u == nil {
		return ctrl.Result{}, nil
	}
	switch u.Step {
	case stepGitdb:
		if c := meta.FindStatusCondition(h.Status.Conditions, conditionGitdbReady); c != nil && c.Reason == "MigrationFailed" {
			r.failed(ctx, h, u, gitdbName(h, "migrate-"+haganeVersionSuffix(gitdbImage(h, "admin"))))
			return ctrl.Result{}, nil
		}
		if haganePod(h) {
			// In one pod gitdb's turn is its migration; its containers
			// roll with Hagane's, in one restart.
			migrated, err := r.podGitdbMigrated(ctx, h, u.GitdbTo)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !migrated {
				r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepGitdb,
					"migrating gitdb's database for "+u.GitdbTo+" first; the pod restarts once, with Hagane's new image too")
				return ctrl.Result{}, nil
			}
		} else if h.Status.GitdbVersion != u.GitdbTo {
			r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepGitdb,
				"upgrading gitdb to "+u.GitdbTo+" first: its migration, then its nodes and routers")
			return ctrl.Result{}, nil
		}
		if u.Plan == planMaintenance && !u.MaintenanceOn {
			u.Step = stepDraining
		} else {
			u.Step = stepMigrating
		}
		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // the next step, at once
	case stepMigrating:
		c := meta.FindStatusCondition(h.Status.Conditions, conditionMigrated)
		switch {
		case c != nil && c.Reason == "MigrationFailed":
			r.failed(ctx, h, u, haganeMigrateJobName(h, u.To))
			return ctrl.Result{}, nil
		case c == nil || c.Status != metav1.ConditionTrue || !strings.HasSuffix(c.Message, u.To):
			r.mark(h, conditionUpgrading, metav1.ConditionTrue, "Migrating", "migrating Hagane's database for "+u.To)
			return ctrl.Result{}, nil
		}
		u.Step = stepRolling
		fallthrough
	case stepRolling:
		rolled, err := r.rolled(ctx, h, u)
		if err != nil || !rolled {
			return ctrl.Result{}, err
		}
		if !u.MaintenanceOn {
			r.upgraded(ctx, h, u)
			return ctrl.Result{}, nil
		}
		u.Step = stepEnding
		fallthrough
	case stepEnding:
		name := haganeUpgradeJob(h, u, "maintenance-off")
		// The new image: it is the release that runs now.
		state, err := r.runJob(ctx, h, name, upgradeComponent, haganeCommandJob(h, u.To, "maintenance", "maintenance", "off"))
		if err != nil {
			return ctrl.Result{}, err
		}
		switch state {
		case jobRunning:
			r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepEnding, "ending the maintenance window ("+name+")")
		case jobFailed:
			r.failed(ctx, h, u, name)
		default:
			u.MaintenanceOn = false
			r.upgraded(ctx, h, u)
		}
	}
	return ctrl.Result{}, nil
}

// upgraded ends the upgrade.
func (r *HaganeReconciler) upgraded(ctx context.Context, h *hyperv1.Hagane, u *hyperv1.HaganeUpgradeStatus) {
	took := ""
	if u.StartedAt != nil {
		took = ", in " + time.Since(u.StartedAt.Time).Round(time.Second).String()
	}
	h.Status.Image, h.Status.Version = u.To, h.Spec.Version
	h.Status.Upgrade = nil
	r.Recorder.Eventf(h, nil, corev1.EventTypeNormal, "Upgraded", conditionUpgrading,
		"upgraded from %s to %s (plan %s%s)", u.From, u.To, u.Plan, took)
	markCondition(h, &h.Status.Conditions, conditionUpgrading, metav1.ConditionFalse, "Upgraded",
		fmt.Sprintf("upgraded from %s to %s (plan %s%s)", u.From, u.To, u.Plan, took))
	markCondition(h, &h.Status.Conditions, conditionUpgradeBlocked, metav1.ConditionFalse, "Upgraded", "the upgrade to "+u.To+" is done")
	if err := r.deleteUpgradeJobs(ctx, h, ""); err != nil {
		// Leftover Jobs are harmless: the next upgrade's names differ.
		markCondition(h, &h.Status.Conditions, conditionUpgrading, metav1.ConditionFalse, "Upgraded",
			"upgraded to "+u.To+"; deleting its Jobs failed: "+err.Error())
	}
}

// abandonUpgrade is the spec asking for what runs again. An upgrade under
// way is dropped; a window it turned on is turned off first.
func (r *HaganeReconciler) abandonUpgrade(ctx context.Context, h *hyperv1.Hagane) error {
	u := h.Status.Upgrade
	if u == nil {
		return nil
	}
	if u.MaintenanceOn {
		name := haganeUpgradeJob(h, u, "maintenance-off")
		state, err := r.runJob(ctx, h, name, upgradeComponent, haganeCommandJob(h, h.Status.Image, "maintenance", "maintenance", "off"))
		if err != nil {
			return err
		}
		switch state {
		case jobRunning:
			r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepEnding,
				"the upgrade to "+u.To+" was called off: ending its maintenance window ("+name+")")
			return nil
		case jobFailed:
			r.failed(ctx, h, u, name)
			return nil
		}
	}
	h.Status.Upgrade = nil
	markCondition(h, &h.Status.Conditions, conditionUpgrading, metav1.ConditionFalse, "CalledOff",
		"the upgrade to "+u.To+" was called off: "+h.Status.Image+" is asked for, and runs")
	markCondition(h, &h.Status.Conditions, conditionUpgradeBlocked, metav1.ConditionFalse, "CalledOff", "no upgrade is asked for")
	return r.deleteUpgradeJobs(ctx, h, "")
}

// deleteUpgradeJobs deletes the upgrade's Jobs but keep.
func (r *HaganeReconciler) deleteUpgradeJobs(ctx context.Context, h *hyperv1.Hagane, keep string) error {
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(h.Namespace), client.MatchingLabels(haganeSelector(h, upgradeComponent))); err != nil {
		return err
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		if j.Name == keep || !metav1.IsControlledBy(j, h) {
			continue
		}
		if err := client.IgnoreNotFound(r.Delete(ctx, j, client.PropagationPolicy(metav1.DeletePropagationBackground))); err != nil {
			return err
		}
	}
	return nil
}

// rolledOut is whether every replica of dep runs image and is available.
// rolled says whether every pod of the upgrade runs u.To: the Deployment,
// then the search nodes, then the registry's door. It marks what it waits
// for, and fails the upgrade on a rollout past its deadline.
func (r *HaganeReconciler) rolled(ctx context.Context, h *hyperv1.Hagane, u *hyperv1.HaganeUpgradeStatus) (bool, error) {
	if haganePod(h) {
		sts := &appsv1.StatefulSet{}
		if err := r.Get(ctx, client.ObjectKey{Name: h.Name, Namespace: h.Namespace}, sts); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if !podRuns(sts, u.To, h.Spec.Gitdb.Version) {
			r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepRolling, "restarting Hagane's pod with "+u.To+
				" and gitdb "+h.Spec.Gitdb.Version)
			return false, nil
		}
		return true, nil
	}
	dep := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKey{Name: h.Name, Namespace: h.Namespace}, dep); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if progressDeadlineExceeded(dep) {
		r.failed(ctx, h, u, h.Name+" (the Deployment's rollout passed its progress deadline)")
		return false, nil
	}
	if !rolledOut(dep, u.To) {
		r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepRolling, "rolling Hagane's pods to "+u.To)
		return false, nil
	}
	// Then the search nodes, which are the API when they run.
	if haganeSearchOn(h) {
		sts := &appsv1.StatefulSet{}
		if err := r.Get(ctx, client.ObjectKey{Name: haganeSearch(h), Namespace: h.Namespace}, sts); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if !searchRolledOut(sts, u.To) {
			r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepRolling, "rolling Hagane's search nodes to "+u.To)
			return false, nil
		}
	}
	// The registry's door last; in one pod, serve is the door.
	if haganeRegistryDoorOn(h) {
		door := &appsv1.Deployment{}
		if err := r.Get(ctx, client.ObjectKey{Name: haganeRegistry(h), Namespace: h.Namespace}, door); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if progressDeadlineExceeded(door) {
			r.failed(ctx, h, u, haganeRegistry(h)+" (the registry door's rollout passed its progress deadline)")
			return false, nil
		}
		if !rolledOut(door, u.To) {
			r.mark(h, conditionUpgrading, metav1.ConditionTrue, stepRolling, "rolling Hagane's registry door to "+u.To)
			return false, nil
		}
	}
	return true, nil
}

func rolledOut(dep *appsv1.Deployment, image string) bool {
	if dep.Status.ObservedGeneration < dep.Generation || len(dep.Spec.Template.Spec.Containers) == 0 ||
		dep.Spec.Template.Spec.Containers[0].Image != image {
		return false
	}
	want := int32(1)
	if dep.Spec.Replicas != nil {
		want = *dep.Spec.Replicas
	}
	s := dep.Status
	return s.UpdatedReplicas == want && s.AvailableReplicas == want && s.Replicas == want
}

func progressDeadlineExceeded(dep *appsv1.Deployment) bool {
	for _, c := range dep.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
			return true
		}
	}
	return false
}

// lastLines is out's last n lines.
func lastLines(out []byte, n int) string {
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

func (r *HaganeReconciler) checkReader() UpgradeCheckReader {
	return r.UpgradeCheck
}
