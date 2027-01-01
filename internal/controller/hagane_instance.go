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
	"reflect"
	"slices"
	"strings"
	"time"

	hapi "github.com/hyperspike/hagane/client"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Users, Orgs, Repos and MigrateRepos on a Hagane
// (docs/design/hagane-resources.md): spec.instance.kind Hagane names a
// Hagane, whose API they call with the operator's token.

const (
	instanceKindHagane = "Hagane"

	// Hagane's roles on a repository.
	roleRead  = "read"
	roleWrite = "write"
	roleAdmin = "admin"

	reasonHaganeNotFound = "HaganeNotFound"
	reasonHaganeNotReady = "HaganeNotReady"
	reasonNotSupported   = "NotSupported"

	// haganeWait is how often a resource waiting for its Hagane looks again:
	// the Hagane and its token Secret aren't watched by the resources'
	// controllers.
	haganeWait = 15 * time.Second
)

// onHagane is whether inst names a Hagane.
func onHagane(inst hyperv1.InstanceType) bool { return inst.Kind == instanceKindHagane }

// haganeAPIBase is where the operator reaches a Hagane's API; tests point
// it at a fake.
var haganeAPIBase = func(h *hyperv1.Hagane, sec *corev1.Secret) string {
	if u := string(sec.Data[fieldURL]); u != "" {
		return u
	}
	return haganeAPIURL(h)
}

// haganeConn is a Hagane, its enterprise and its API as the operator.
type haganeConn struct {
	hagane     *hyperv1.Hagane
	enterprise string
	api        *hapi.ClientWithResponses
	// base is where the operator reaches the API, .../api/v1.
	base string
}

// haganeFor connects to the Hagane inst names. With no error and no
// connection, reason and message say what it waits for.
func haganeFor(ctx context.Context, c client.Client, inst hyperv1.InstanceType, ns string) (*haganeConn, string, string, error) {
	key := client.ObjectKey{Name: inst.Name, Namespace: inst.Namespace}
	if key.Namespace == "" {
		key.Namespace = ns
	}
	h := &hyperv1.Hagane{}
	if err := c.Get(ctx, key, h); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, reasonHaganeNotFound, "no Hagane " + key.String(), nil
		}
		return nil, "", "", err
	}
	return haganeConnFor(ctx, c, h)
}

// haganeConnFor connects to Hagane h as the operator: with its SVID once
// its bot is bound to it, otherwise with its token.
func haganeConnFor(ctx context.Context, c client.Client, h *hyperv1.Hagane) (*haganeConn, string, string, error) {
	key := client.ObjectKeyFromObject(h)
	if sp := h.Status.Spiffe; sp != nil && sp.Credential == hyperv1.HaganeCredentialSPIFFE {
		// The operator's JWT-SVID, once its bot is bound to it (§3).
		id, aud := sp.OperatorID, sp.Audience
		base := haganeAPIBase(h, &corev1.Secret{})
		api, err := newHaganeAPI(base, func(ctx context.Context) (string, error) {
			return operatorSVIDs.JWT(ctx, id, aud)
		})
		if err != nil {
			return nil, "", "", err
		}
		return &haganeConn{hagane: h, enterprise: h.Status.Enterprise, api: api, base: base}, "", "", nil
	}
	sec := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKey{Name: haganeOperatorToken(h), Namespace: h.Namespace}, sec)
	if apierrors.IsNotFound(err) || (err == nil && len(sec.Data[fieldToken]) == 0) {
		return nil, reasonHaganeNotReady, "waiting for the Hagane " + key.String() + " to mint the operator's token", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	token := strings.TrimSpace(string(sec.Data[fieldToken]))
	base := haganeAPIBase(h, sec)
	api, err := newHaganeAPI(base, func(context.Context) (string, error) { return token, nil })
	if err != nil {
		return nil, "", "", err
	}
	return &haganeConn{hagane: h, enterprise: string(sec.Data[fieldEnterprise]), api: api, base: base}, "", "", nil
}

// newHaganeAPI is Hagane's generated client at base, authenticating with
// the bearer credential auth gives for each request.
func newHaganeAPI(base string, auth func(context.Context) (string, error)) (*hapi.ClientWithResponses, error) {
	return hapi.NewClientWithResponses(base,
		hapi.WithHTTPClient(&http.Client{Timeout: 30 * time.Second}),
		hapi.WithRequestEditorFn(func(ctx context.Context, r *http.Request) error {
			cred, err := auth(ctx)
			if err != nil {
				return err
			}
			r.Header.Set("Authorization", "Bearer "+cred)
			r.Header.Set("User-Agent", "forge-operator")
			return nil
		}))
}

// statusOf is a generated response: its status, and its Body field.
type statusOf interface {
	StatusCode() int
}

// haganeErr is an answer other than want, as an error naming what was
// asked, with Hagane's problem detail when it gave one.
func haganeErr(what string, r statusOf, err error, want ...int) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if slices.Contains(want, r.StatusCode()) {
		return nil
	}
	var b []byte
	if v := reflect.ValueOf(r); v.Kind() == reflect.Pointer && !v.IsNil() {
		if f := v.Elem().FieldByName("Body"); f.IsValid() {
			b, _ = reflect.TypeAssert[[]byte](f)
		}
	}
	return &haganeError{what: what, status: r.StatusCode(), detail: problemDetail(b)}
}

// haganeError is Hagane answering other than asked.
type haganeError struct {
	what   string
	status int
	detail string
}

func (e *haganeError) Error() string {
	return fmt.Sprintf("%s: Hagane answered %d: %s", e.what, e.status, e.detail)
}

// problemDetail is a problem's detail, or the body's start.
func problemDetail(body []byte) string {
	var p struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &p) == nil && p.Detail != "" {
		return p.Detail
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// notOnHagane marks a resource whose kind Hagane has no equivalent of:
// left alone, and its finalizer does nothing on delete.
func notOnHagane(obj client.Object, conds *[]metav1.Condition, what, instead string) {
	markCondition(obj, conds, conditionReady, metav1.ConditionFalse, reasonNotSupported,
		what+" isn't something Hagane has; "+instead)
}

// waitHagane is the result for a resource waiting for its Hagane.
func waitHagane() ctrl.Result { return ctrl.Result{RequeueAfter: haganeWait} }

// orgOnHagane is whether the Org ref names lives on a Hagane. An Org that
// isn't there yet is taken as not.
func orgOnHagane(ctx context.Context, c client.Client, ref *hyperv1.OrgRef, ns string) (bool, error) {
	if ref == nil || ref.Name == "" {
		return false, nil
	}
	key := client.ObjectKey{Name: ref.Name, Namespace: ref.Namespace}
	if key.Namespace == "" {
		key.Namespace = ns
	}
	org := &hyperv1.Org{}
	if err := c.Get(ctx, key, org); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return onHagane(org.Spec.Instance), nil
}

// refusedOnHagane records NotSupported on a resource of a kind Hagane has
// no equivalent of, and drops its finalizer, which would wait on a Gitea.
func refusedOnHagane(ctx context.Context, c client.Client, obj client.Object, conds *[]metav1.Condition,
	finalizer, what, instead string) (ctrl.Result, error) {
	if finalizer != "" && controllerutil.RemoveFinalizer(obj, finalizer) {
		if err := c.Update(ctx, obj); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, nil
	}
	notOnHagane(obj, conds, what, instead)
	return ctrl.Result{}, c.Status().Update(ctx, obj)
}
