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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/internal/hagane"
)

// A scale set is registered with Hagane (Hagane's
// docs/design/runner-autoscaling.md, "Registered scale sets"), which then
// splits the demand across every live registered scale set of the org and
// its repositories, whichever operator or cluster runs them. The
// registration holds a lease the controller renews at every poll; once it
// runs out, Hagane counts the scale set's jobs for the others. The token
// rotation CronJob doesn't renew it: a stopped operator runs no runners.

const (
	conditionRegistered      = "Registered"
	reasonRegistered         = "Registered"
	reasonNameTaken          = "NameTaken"
	reasonRegistrationFailed = "RegistrationFailed"
	reasonNotRegistered      = "NotRegistered"

	haganeLeaseMin = 2 * time.Minute
	haganeLeaseMax = time.Hour
)

// haganeScaleSetName is the name a scale set is registered with in Hagane.
func haganeScaleSetName(s *hyperv1.HaganeRunnerScaleSet) string {
	if s.Spec.ScaleSetName != "" {
		return s.Spec.ScaleSetName
	}
	return s.Namespace + "/" + s.Name
}

// haganeLease is how long a heartbeat holds the registration: four polls,
// so a missed one or two don't let it run out, within Hagane's limits.
func haganeLease(settings haganeSettings) time.Duration {
	return min(max(4*settings.poll, haganeLeaseMin), haganeLeaseMax)
}

// registerHagane registers the scale set with Hagane, or renews its lease,
// and reports whether it is registered as this scale set's, so that its
// share of the demand may be read. A heartbeat that fails for a moment
// leaves it registered: Hagane counts it nothing once the lease has run
// out. Taken by another scaler, it isn't, and runs nothing. refused is
// Hagane refusing the token (401, 403, or 404 for a scope it can't see).
func (r *HaganeRunnerScaleSetReconciler) registerHagane(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	hc *hagane.Client, settings haganeSettings) (ok bool, refused error) {
	scope := haganeScope(s)
	name, class, lease := haganeScaleSetName(s), haganeClass(s), haganeLease(settings)
	labels := slices.Clone(haganeLabelNames(s))
	slices.Sort(labels)
	register := func() (hagane.ScaleSet, error) {
		return hc.RegisterScaleSet(ctx, scope, name, class, labels, lease)
	}
	var (
		set hagane.ScaleSet
		err error
	)
	id := s.Status.ScaleSetID
	switch {
	case id != 0 && s.Status.ScaleSetName == name:
		set, err = hc.HeartbeatScaleSet(ctx, scope, id, lease)
		switch {
		case err == nil && (set.Class != class || !slices.Equal(set.Labels, labels)):
			set, err = register() // the spec changed
		case hagane.IsStatus(err, http.StatusNotFound), errors.Is(err, hagane.ErrNotManager):
			// Removed by an admin, or taken over once its lease ran out.
			set, err = register()
		}
	default:
		if id != 0 {
			// Renamed: the old name goes.
			if derr := hc.DeleteScaleSet(ctx, scope, id); derr != nil {
				log.FromContext(ctx).Error(derr, "deregistering the scale set's old name", "name", s.Status.ScaleSetName)
			}
		}
		set, err = register()
	}
	switch {
	case errors.Is(err, hagane.ErrTaken):
		s.Status.ScaleSetID, s.Status.ScaleSetName, s.Status.LeaseExpiresAt = 0, "", nil
		msg := fmt.Sprintf("another scaler registered %q for the runners of %s, and its lease is live; "+
			"set spec.scaleSetName to register this one under another name", name, scope)
		if c := meta.FindStatusCondition(s.Status.Conditions, conditionRegistered); c == nil || c.Reason != reasonNameTaken {
			r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, reasonNameTaken, "Register", "%s", msg)
		}
		markCondition(s, &s.Status.Conditions, conditionRegistered, metav1.ConditionFalse, reasonNameTaken, msg)
		return false, nil
	case err != nil:
		markCondition(s, &s.Status.Conditions, conditionRegistered, metav1.ConditionFalse, reasonRegistrationFailed,
			fmt.Sprintf("registering %q with Hagane: %v", name, err))
		if hagane.IsStatus(err, http.StatusUnauthorized) || hagane.IsStatus(err, http.StatusForbidden) ||
			hagane.IsStatus(err, http.StatusNotFound) {
			return false, err
		}
		return s.Status.ScaleSetID != 0 && s.Status.ScaleSetName == name, nil
	}
	if s.Status.ScaleSetID != set.ID {
		r.Recorder.Eventf(s, nil, corev1.EventTypeNormal, "ScaleSetRegistered", "Register",
			"registered %q with Hagane for the runners of %s", name, scope)
	}
	exp := metav1.NewTime(set.LeaseExpiresAt.UTC().Truncate(time.Second))
	s.Status.ScaleSetID, s.Status.ScaleSetName, s.Status.LeaseExpiresAt = set.ID, name, &exp
	msg := fmt.Sprintf("registered as %q; the lease is renewed at every poll", name)
	if set.LeaseFrozen {
		msg = fmt.Sprintf("registered as %q; Hagane is read-only, and holds the lease until it can be renewed", name)
	}
	markCondition(s, &s.Status.Conditions, conditionRegistered, metav1.ConditionTrue, reasonRegistered, msg)
	return true, nil
}

// deregisterHagane removes the scale set's registration, so Hagane counts
// its jobs for the others at once rather than when its lease runs out.
func (r *HaganeRunnerScaleSetReconciler) deregisterHagane(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	hc *hagane.Client) error {
	if s.Status.ScaleSetID == 0 {
		return nil
	}
	return hc.DeleteScaleSet(ctx, haganeScope(s), s.Status.ScaleSetID)
}
