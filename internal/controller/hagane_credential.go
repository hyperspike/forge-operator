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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/internal/hagane"
)

// The scaler's credential rotates itself (Hagane's
// docs/design/runner-autoscaling.md, "Rotating the scaler's credential"):
// the operator swaps the token in credentialsSecretRef for a new one well
// before it expires, writes the new one back, then has Hagane revoke the
// old. What it knows of the token lives in the Secret's annotations, so a
// restarted operator picks up where it left off.
const (
	// haganeTokenLifetime is how long each new token lives (the org's
	// token policy may cut it), and haganeTokenRenewAfter how old one gets
	// before it is rotated (or half its life, if that's sooner): 29 days to
	// notice a failing rotation, and for a stopped operator to come back.
	haganeTokenLifetime   = 30 * 24 * time.Hour
	haganeTokenRenewAfter = 24 * time.Hour
	// haganeRotationRetry spaces attempts after a failure.
	haganeRotationRetry = 5 * time.Minute

	// The token's annotations: which token they describe (a hash), when it
	// expires and was made, and whether the one it replaced is still to
	// be revoked.
	haganeTokenFingerprintAnnotation = "hyperspike.io/hagane-token-fingerprint"
	haganeTokenExpiresAnnotation     = "hyperspike.io/hagane-token-expires-at"
	haganeTokenRotatedAnnotation     = "hyperspike.io/hagane-token-rotated-at"
	haganeTokenRevokeAnnotation      = "hyperspike.io/hagane-token-revoke-previous"

	conditionCredentialRotated = "CredentialRotated"
	reasonRotated              = "Rotated"
	reasonRotationFailing      = "RotationFailing"
	reasonSuperseded           = "Superseded"
	reasonNotRotatable         = "NotRotatable"
)

// haganeRotations serialises rotating each Secret, so two scale sets that
// share one don't rotate it twice; and remembers each scale set's last
// failure, to space its retries.
var haganeRotations = struct {
	sync.Mutex
	locks  map[types.NamespacedName]*sync.Mutex
	failed map[types.UID]time.Time
}{locks: map[types.NamespacedName]*sync.Mutex{}, failed: map[types.UID]time.Time{}}

func haganeRotationLock(key types.NamespacedName) *sync.Mutex {
	haganeRotations.Lock()
	defer haganeRotations.Unlock()
	m, ok := haganeRotations.locks[key]
	if !ok {
		m = &sync.Mutex{}
		haganeRotations.locks[key] = m
	}
	return m
}

func haganeRotationFailed(key types.UID, at time.Time) {
	haganeRotations.Lock()
	defer haganeRotations.Unlock()
	if at.IsZero() {
		delete(haganeRotations.failed, key)
	} else {
		haganeRotations.failed[key] = at
	}
}

func haganeLastRotationFailure(key types.UID) time.Time {
	haganeRotations.Lock()
	defer haganeRotations.Unlock()
	return haganeRotations.failed[key]
}

func tokenFingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

// haganeTokenState is what the Secret's annotations say of its token, if
// they describe the token it holds.
type haganeTokenState struct {
	known              bool
	expires, rotated   time.Time
	revokePrevious     bool
	secret             *corev1.Secret
	token, fingerprint string
}

func readHaganeTokenState(secret *corev1.Secret, key string) (haganeTokenState, error) {
	raw, ok := secret.Data[key]
	if !ok {
		return haganeTokenState{}, fmt.Errorf("secret %s has no key %s", secret.Name, key)
	}
	st := haganeTokenState{secret: secret, token: strings.TrimSpace(string(raw))}
	st.fingerprint = tokenFingerprint(st.token)
	a := secret.Annotations
	if a[haganeTokenFingerprintAnnotation] != st.fingerprint {
		return st, nil
	}
	exp, err1 := time.Parse(time.RFC3339, a[haganeTokenExpiresAnnotation])
	rot, err2 := time.Parse(time.RFC3339, a[haganeTokenRotatedAnnotation])
	if err1 != nil || err2 != nil {
		return st, nil
	}
	st.known, st.expires, st.rotated = true, exp, rot
	st.revokePrevious = a[haganeTokenRevokeAnnotation] == "true"
	return st, nil
}

// renewAt is when a token the operator made is rotated: a day after it
// was, or halfway through its life if that is sooner.
func (st haganeTokenState) renewAt() time.Time {
	return st.rotated.Add(min(haganeTokenRenewAfter, st.expires.Sub(st.rotated)/2))
}

// rotateHaganeCredential keeps the scale set's token fresh, and returns
// the client to use for the rest of the reconcile, on the newest token.
// It is the fast path; the scale set's CronJob (hagane_rotation_job.go)
// does the same when the controller isn't running. A failure leaves the
// scale set on the token it has, and says so (condition, event, metric);
// it is retried every haganeRotationRetry.
func (r *HaganeRunnerScaleSetReconciler) rotateHaganeCredential(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	hc *hagane.Client) *hagane.Client {
	ref := s.Spec.CredentialsSecretRef
	key := types.NamespacedName{Namespace: s.Namespace, Name: ref.Name}
	lock := haganeRotationLock(key)
	lock.Lock()
	defer lock.Unlock()
	now := r.now()
	// The failures series starts at 0, so increase() sees the first one.
	haganeCredentialRotationFailures.WithLabelValues(s.Namespace, s.Name)

	last := haganeLastRotationFailure(s.UID)
	rot := HaganeTokenRotation{Client: r.Client, Reader: r.reader(), Now: r.now, Holder: haganeControllerHolder}
	out, err := rot.Rotate(ctx, key, ref.Key, hc, haganeScope(s), last.IsZero() || now.Sub(last) >= haganeRotationRetry)
	if out.Client != nil {
		hc = out.Client
	}
	if out.State.known {
		r.observeCredential(s, out.State)
	}
	switch {
	case errors.Is(err, ErrHaganeRotationBusy):
		// The CronJob, or another scale set sharing the Secret, is at it.
		return hc
	case errors.Is(err, hagane.ErrNotRotatable):
		r.markRotationFailed(s, now, reasonNotRotatable, fmt.Errorf(
			"the token in secret %s isn't a bot's, so it can't rotate: give the scale set an org bot's token (%w)", ref.Name, err),
			out.State.expires)
		return hc
	case errors.Is(err, hagane.ErrSuperseded):
		r.markRotationFailed(s, now, reasonSuperseded, fmt.Errorf(
			"the token in secret %s was rotated by someone else, whose new token is in use; put that token in the secret (%w)",
			ref.Name, err), out.State.expires)
		return hc
	case err != nil:
		r.markRotationFailed(s, now, reasonRotationFailing, fmt.Errorf("rotating the token in secret %s: %w", ref.Name, err),
			out.State.expires)
		return hc
	}
	if out.Deferred || !out.State.known {
		return hc // due, but waiting out a recent failure
	}
	if out.Rotated {
		haganeRotationFailed(s.UID, time.Time{})
		r.Recorder.Eventf(s, nil, corev1.EventTypeNormal, "CredentialRotated", "Rotate",
			"rotated the token in secret %s; the new one expires at %s", ref.Name, out.State.expires.UTC().Format(time.RFC3339))
	}
	if out.Rotated || now.Before(out.State.renewAt()) {
		markCondition(s, &s.Status.Conditions, conditionCredentialRotated, metav1.ConditionTrue, reasonRotated,
			fmt.Sprintf("the token expires at %s; it is rotated at %s", out.State.expires.UTC().Format(time.RFC3339),
				out.State.renewAt().UTC().Format(time.RFC3339)))
	}
	return hc
}

func (r *HaganeRunnerScaleSetReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// observeCredential records the token's expiry in status and the metric.
func (r *HaganeRunnerScaleSetReconciler) observeCredential(s *hyperv1.HaganeRunnerScaleSet, st haganeTokenState) {
	exp, rot := metav1.NewTime(st.expires.UTC().Truncate(time.Second)), metav1.NewTime(st.rotated.UTC().Truncate(time.Second))
	s.Status.CredentialExpiresAt, s.Status.CredentialRotatedAt = &exp, &rot
	haganeCredentialExpiry.WithLabelValues(s.Namespace, s.Name).Set(float64(st.expires.Unix()))
}

// markRotationFailed says a rotation failed: the condition, a warning
// event and the failures metric, with how long the token has left.
func (r *HaganeRunnerScaleSetReconciler) markRotationFailed(s *hyperv1.HaganeRunnerScaleSet, now time.Time, reason string,
	err error, expires time.Time) {
	haganeRotationFailed(s.UID, now)
	haganeCredentialRotationFailures.WithLabelValues(s.Namespace, s.Name).Inc()
	msg := err.Error()
	if !expires.IsZero() {
		msg += fmt.Sprintf("; the token expires at %s, in %s", expires.UTC().Format(time.RFC3339),
			expires.Sub(now).Truncate(time.Minute))
	}
	markCondition(s, &s.Status.Conditions, conditionCredentialRotated, metav1.ConditionFalse, reason, msg)
	r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, "CredentialRotationFailed", "Rotate", "%s", msg)
}

// --- overlapping scale sets ---

// haganeScaleSetName is how a scale set is named to Hagane among its peers.
func haganeScaleSetName(s *hyperv1.HaganeRunnerScaleSet) string {
	return s.Namespace + "/" + s.Name
}

// haganeRank orders scale sets as Hagane does for a job they both fit: a
// repository's before an org's, then the fewest labels, then the lowest
// name, byte by byte.
func haganeRank(a, b *hyperv1.HaganeRunnerScaleSet) int {
	scope := func(s *hyperv1.HaganeRunnerScaleSet) int {
		if s.Spec.Repository != "" {
			return 0
		}
		return 1
	}
	return cmp.Or(cmp.Compare(scope(a), scope(b)), cmp.Compare(len(haganeLabelNames(a)), len(haganeLabelNames(b))),
		strings.Compare(haganeScaleSetName(a), haganeScaleSetName(b)))
}

// haganePeersRefused are the Ready reasons of a scale set that can't run
// anything, so it claims no jobs from the others.
var haganePeersRefused = []string{"CredentialsUnavailable", "HaganeRefused"}

// haganePeers are the scale sets that could take the same jobs as s and
// rank before it, for Hagane to count those jobs for them: the same
// Hagane, org and class, and the org's or s's repository. Those being
// deleted, or that Hagane refuses, are left out.
func (r *HaganeRunnerScaleSetReconciler) haganePeers(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) ([]hagane.Peer, error) {
	list := &hyperv1.HaganeRunnerScaleSetList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	url := strings.TrimSuffix(s.Spec.URL, "/")
	var peers []*hyperv1.HaganeRunnerScaleSet
	for i := range list.Items {
		p := &list.Items[i]
		if p.UID == s.UID || !p.DeletionTimestamp.IsZero() || strings.TrimSuffix(p.Spec.URL, "/") != url ||
			!strings.EqualFold(p.Spec.Org, s.Spec.Org) || haganeClass(p) != haganeClass(s) {
			continue
		}
		if p.Spec.Repository != "" && s.Spec.Repository != "" && !strings.EqualFold(p.Spec.Repository, s.Spec.Repository) {
			continue
		}
		if c := meta.FindStatusCondition(p.Status.Conditions, conditionReady); c != nil && c.Status == metav1.ConditionFalse &&
			slices.Contains(haganePeersRefused, c.Reason) {
			continue
		}
		if haganeRank(p, s) < 0 {
			peers = append(peers, p)
		}
	}
	slices.SortFunc(peers, haganeRank)
	out := make([]hagane.Peer, 0, min(len(peers), 50))
	for _, p := range peers[:min(len(peers), 50)] {
		out = append(out, hagane.Peer{Name: haganeScaleSetName(p), Repository: p.Spec.Repository, Labels: haganeLabelNames(p)})
	}
	return out, nil
}
