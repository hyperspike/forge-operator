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
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"hyperspike.io/forge-operator/internal/hagane"
)

// One rotation of a scaler's token, done by the controller (its fast path)
// or by the scale set's CronJob, whichever gets there first. They agree
// through the Secret: a rotation first claims it with the
// haganeTokenRotatingAnnotation lease, written with the Secret's
// resourceVersion, so of two that start together only one claims it and
// the other backs off (ErrHaganeRotationBusy). The new token is stored
// only while the Secret still holds the old one and the lease.
const (
	haganeTokenRotatingAnnotation = "hyperspike.io/hagane-token-rotating" // #nosec G101 -- an annotation name, not a credential
	// haganeRotationLease is how long a claim holds: longer than a rotation
	// takes, so a holder that died doesn't block the next for long.
	haganeRotationLease    = 10 * time.Minute
	haganeControllerHolder = "controller"
)

// ErrHaganeRotationBusy is a rotation that found another under way.
var ErrHaganeRotationBusy = errors.New("another rotation of the token is under way")

// HaganeTokenRotation rotates the scaler token in one Secret.
type HaganeTokenRotation struct {
	Client client.Client
	// Reader reads the Secret past any cache; the Client when nil.
	Reader client.Reader
	Now    func() time.Time
	// Holder names who rotates, in the lease.
	Holder string
}

// HaganeRotationOutcome is what a rotation found and did.
type HaganeRotationOutcome struct {
	// State is the token the Secret holds now; known when the operator
	// made it.
	State haganeTokenState
	// Rotated says this call rotated it; Deferred that it was due but
	// mayRotate was false.
	Rotated, Deferred bool
	// Client is hc on the Secret's newest token.
	Client *hagane.Client
}

func (h HaganeTokenRotation) reader() client.Reader {
	if h.Reader != nil {
		return h.Reader
	}
	return h.Client
}

func (h HaganeTokenRotation) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// Rotate finishes revoking a replaced token if that was left undone, then,
// if the token is due (or isn't the operator's) and mayRotate, rotates it:
// claim the Secret, rotate at Hagane, store the new token, revoke the old.
func (h HaganeTokenRotation) Rotate(ctx context.Context, key types.NamespacedName, dataKey string, hc *hagane.Client,
	scope hagane.Scope, mayRotate bool) (HaganeRotationOutcome, error) {
	now := h.now()
	secret := &corev1.Secret{}
	if err := h.reader().Get(ctx, key, secret); err != nil {
		return HaganeRotationOutcome{}, fmt.Errorf("reading secret %s: %w", key.Name, err)
	}
	st, err := readHaganeTokenState(secret, dataKey)
	if err != nil {
		return HaganeRotationOutcome{}, err
	}
	hc = hc.WithToken(st.token)
	out := HaganeRotationOutcome{State: st, Client: hc}
	if st.known && st.revokePrevious {
		// The new token was stored; the one it replaced goes now.
		h.revokePrevious(ctx, key, dataKey, hc, scope, st.token)
	}
	if st.known && now.Before(st.renewAt()) {
		return out, nil
	}
	if !mayRotate {
		out.Deferred = true
		return out, nil
	}
	if err := h.claim(ctx, key, dataKey, st.token, now); err != nil {
		return out, err
	}
	rt, err := hc.RotateToken(ctx, scope, haganeTokenLifetime)
	if err != nil {
		h.release(ctx, key, dataKey, st.token)
		return out, err
	}
	// Store the new token. If this fails the old one still works for its
	// overlap, and the next attempt rotates from it again, which replaces
	// the new token no one stored.
	next := haganeTokenState{known: true, token: rt.Token, fingerprint: tokenFingerprint(rt.Token), expires: rt.ExpiresAt,
		rotated: now, revokePrevious: true}
	if err := h.store(ctx, key, dataKey, st.token, next); err != nil {
		h.release(ctx, key, dataKey, st.token)
		return out, fmt.Errorf("writing the new token to secret %s: %w", key.Name, err)
	}
	hc = hc.WithToken(rt.Token)
	h.revokePrevious(ctx, key, dataKey, hc, scope, rt.Token)
	next.revokePrevious = false
	return HaganeRotationOutcome{State: next, Rotated: true, Client: hc}, nil
}

// claim takes the Secret's rotation lease, unless another holder has a
// live one; the Secret's resourceVersion makes two claims at once fail
// all but one.
func (h HaganeTokenRotation) claim(ctx context.Context, key types.NamespacedName, dataKey, token string, now time.Time) error {
	secret := &corev1.Secret{}
	if err := h.reader().Get(ctx, key, secret); err != nil {
		return err
	}
	if strings.TrimSpace(string(secret.Data[dataKey])) != token {
		return ErrHaganeRotationBusy // rotated meanwhile
	}
	if holder, at, ok := strings.Cut(secret.Annotations[haganeTokenRotatingAnnotation], " "); ok && holder != h.Holder {
		if t, err := time.Parse(time.RFC3339, at); err == nil && now.Sub(t) < haganeRotationLease {
			return ErrHaganeRotationBusy
		}
	}
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Annotations[haganeTokenRotatingAnnotation] = h.Holder + " " + now.UTC().Format(time.RFC3339)
	err := h.Client.Update(ctx, secret)
	if apierrors.IsConflict(err) {
		return ErrHaganeRotationBusy
	}
	return err
}

func (h HaganeTokenRotation) holds(secret *corev1.Secret) bool {
	holder, _, _ := strings.Cut(secret.Annotations[haganeTokenRotatingAnnotation], " ")
	return holder == h.Holder
}

// release gives up the lease after a failed rotation.
func (h HaganeTokenRotation) release(ctx context.Context, key types.NamespacedName, dataKey, token string) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret := &corev1.Secret{}
		if err := h.reader().Get(ctx, key, secret); err != nil {
			return err
		}
		if strings.TrimSpace(string(secret.Data[dataKey])) != token || !h.holds(secret) {
			return nil
		}
		delete(secret.Annotations, haganeTokenRotatingAnnotation)
		return h.Client.Update(ctx, secret)
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "releasing the token rotation's lease; it lapses anyway", "secret", key.Name)
	}
}

// store writes next to the Secret's key, if it still holds old and the
// lease, and drops the lease.
func (h HaganeTokenRotation) store(ctx context.Context, key types.NamespacedName, dataKey, old string,
	next haganeTokenState) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret := &corev1.Secret{}
		if err := h.reader().Get(ctx, key, secret); err != nil {
			return err
		}
		if strings.TrimSpace(string(secret.Data[dataKey])) != old {
			return errors.New("the secret's token changed while it was rotated")
		}
		if !h.holds(secret) {
			return errors.New("another rotation took the secret's lease")
		}
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		secret.Data[dataKey] = []byte(next.token)
		delete(secret.Annotations, haganeTokenRotatingAnnotation)
		secret.Annotations[haganeTokenFingerprintAnnotation] = next.fingerprint
		secret.Annotations[haganeTokenExpiresAnnotation] = next.expires.UTC().Format(time.RFC3339)
		secret.Annotations[haganeTokenRotatedAnnotation] = next.rotated.UTC().Format(time.RFC3339)
		if next.revokePrevious {
			secret.Annotations[haganeTokenRevokeAnnotation] = "true"
		}
		return h.Client.Update(ctx, secret)
	})
}

// revokePrevious revokes the token the Secret's replaced and records it;
// left undone, the annotation stays and the next rotation tries again.
func (h HaganeTokenRotation) revokePrevious(ctx context.Context, key types.NamespacedName, dataKey string, hc *hagane.Client,
	scope hagane.Scope, token string) {
	if err := hc.RevokePreviousToken(ctx, scope); err != nil {
		log.FromContext(ctx).Error(err, "revoking the token the scaler's replaced; it expires within the hour anyway")
		return
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret := &corev1.Secret{}
		if err := h.reader().Get(ctx, key, secret); err != nil {
			return err
		}
		if strings.TrimSpace(string(secret.Data[dataKey])) != token || secret.Annotations[haganeTokenRevokeAnnotation] == "" {
			return nil
		}
		delete(secret.Annotations, haganeTokenRevokeAnnotation)
		return h.Client.Update(ctx, secret)
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "recording the previous token's revocation")
	}
}

// HaganeRotateOptions are the rotate-hagane-token subcommand's settings,
// which the scale set's CronJob passes as flags.
type HaganeRotateOptions struct {
	Namespace, Secret, Key string
	URL, Org, Repository   string
	CAFile                 string
	Holder                 string
}

// RunHaganeTokenRotation is the rotate-hagane-token subcommand: one
// rotation of the Secret's token if it is due, as the controller would do
// it. Not due, or another rotation under way, is success.
func RunHaganeTokenRotation(ctx context.Context, o HaganeRotateOptions) error {
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	var ca []byte
	if o.CAFile != "" {
		if ca, err = os.ReadFile(o.CAFile); err != nil {
			return err
		}
	}
	hc, err := hagane.New(o.URL, "", ca)
	if err != nil {
		return err
	}
	rot := HaganeTokenRotation{Client: c, Holder: o.Holder}
	out, err := rot.Rotate(ctx, types.NamespacedName{Namespace: o.Namespace, Name: o.Secret}, o.Key, hc,
		hagane.Scope{Org: o.Org, Repository: o.Repository}, true)
	logger := log.FromContext(ctx)
	switch {
	case errors.Is(err, ErrHaganeRotationBusy):
		logger.Info("another rotation of the token is under way; leaving it to that one")
		return nil
	case err != nil:
		return err
	case out.Rotated:
		logger.Info("rotated the token", "secret", o.Secret, "expires", out.State.expires.UTC().Format(time.RFC3339))
	default:
		logger.Info("the token isn't due", "secret", o.Secret, "rotateAt", out.State.renewAt().UTC().Format(time.RFC3339))
	}
	return nil
}
