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
	"time"

	"github.com/google/uuid"
	hapi "github.com/hyperspike/hagane/client"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// A User on a Hagane. A bot (bot: true) is an enterprise bot, made by the
// operator's bot, with its tokens in Secrets as on Gitea; a bot's token
// lives at most 30 days, so each is replaced every 20 at the latest. A
// person is provisioned through the Hagane's SCIM provider, as
// loginName, the subject they sign in as, or, on a Hagane with no
// identity provider, is invited to a local account.

const (
	// haganeTokenLife is how long a bot's token is minted for, Hagane's
	// most; haganeTokenRotate is when it is replaced at the latest.
	haganeTokenLife   = 30 * 24 * time.Hour
	haganeTokenRotate = 20 * 24 * time.Hour

	haganeTokenIDAnnotation = "hyperspike.io/hagane-token-id" // #nosec G101 -- an annotation name, not a credential

	reasonLoginNameRequired         = "LoginNameRequired"
	reasonManagedByIdentityProvider = "ManagedByIdentityProvider"
)

// haganeScopes maps a token's scopes onto Hagane's: Gitea's read: and
// write: scopes to their equivalents, Hagane's own as they are. all is
// every permission the bot has, which is no narrowing at all (nil).
func haganeScopes(scopes []string) ([]string, error) {
	var out []string
	add := func(s ...string) {
		for _, x := range s {
			if !slices.Contains(out, x) {
				out = append(out, x)
			}
		}
	}
	for _, s := range scopes {
		switch s {
		case "all":
			return nil, nil
		case "read:repository":
			add("repo:read", "pulls:read")
		case "write:repository":
			add("repo:read", "repo:write", "pulls:read", "pulls:write")
		case "read:issue":
			add("issues:read")
		case "write:issue":
			add("issues:read", "issues:write")
		case "read:package":
			add("packages:read")
		case "write:package":
			add("packages:read", "packages:write")
		case "read:user":
			add("user:read")
		case "write:user":
			add("user:read", "user:profile")
		case "read:notification", "write:notification":
			add("user:notifications")
		default:
			verb, _, _ := strings.Cut(s, ":")
			if verb == roleRead || verb == "write" {
				return nil, fmt.Errorf("the scope %s has no equivalent on Hagane; name Hagane's scopes, such as org:members", s)
			}
			add(s)
		}
	}
	return out, nil
}

// haganeTokenRotation is how long a token of t is kept: rotateAfterHours,
// at most haganeTokenRotate.
func haganeTokenRotation(t *hyperv1.AccessToken) time.Duration {
	if t.RotateAfterHours != nil {
		if d := time.Duration(*t.RotateAfterHours) * time.Hour; d < haganeTokenRotate {
			return d
		}
	}
	return haganeTokenRotate
}

// haganeTokenGrace is how long a replaced token keeps working: the spec's
// grace period, or an hour.
func haganeTokenGrace(t *hyperv1.AccessToken) time.Duration {
	if t.GracePeriodMinutes != nil {
		return time.Duration(*t.GracePeriodMinutes) * time.Minute
	}
	return defaultTokenGracePeriod
}

// userIgnoredOnHagane names the User's settings that have no place on a
// Hagane, for a bot or a person.
func userIgnoredOnHagane(u *hyperv1.User) []string {
	person := !u.Spec.Bot
	var out []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"password", u.Spec.Password.Name != ""},
		{"sourceId", u.Spec.SourceId != 0},
		{"sshkeys", len(u.Spec.SSHkeys) > 0},
		{"admin", u.Spec.Admin},
		{"sendNotify", u.Spec.SendNotify},
		{"visibility", u.Spec.Visibility != ""},
		{"actions", u.Spec.Actions != nil},
		{"tokens", person && len(u.Spec.Tokens) > 0},
		{"email", !person && u.Spec.Email != ""},
		{"loginName", person && u.Status.LocalAccount != nil && u.Spec.LoginName != ""},
	} {
		if f.set {
			out = append(out, f.name)
		}
	}
	return out
}

func (r *UserReconciler) reconcileUserOnHagane(ctx context.Context, user *hyperv1.User, deleting bool) (ctrl.Result, error) {
	if user.Spec.Bot {
		return r.reconcileHaganeBot(ctx, user, deleting)
	}
	return r.reconcileHaganePerson(ctx, user, deleting)
}

func (r *UserReconciler) userReady(user *hyperv1.User, text string) {
	if ignored := userIgnoredOnHagane(user); len(ignored) > 0 {
		text += "; Hagane has no " + strings.Join(ignored, ", ") + " for this user, so those are ignored"
	}
	markCondition(user, &user.Status.Conditions, conditionReady, metav1.ConditionTrue, reasonSynced, text)
}

func (r *UserReconciler) userNotReady(user *hyperv1.User, reason, msg string) {
	markCondition(user, &user.Status.Conditions, conditionReady, metav1.ConditionFalse, reason, msg)
}

// reconcileHaganeBot keeps an enterprise bot and its tokens.
func (r *UserReconciler) reconcileHaganeBot(ctx context.Context, user *hyperv1.User, deleting bool) (ctrl.Result, error) {
	conn, reason, msg, err := haganeFor(ctx, r.Client, user.Spec.Instance, user.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if conn == nil {
		if deleting && (!user.Status.Provisioned || reason == reasonHaganeNotFound) {
			return ctrl.Result{}, r.removeFinalizer(ctx, user)
		}
		r.userNotReady(user, reason, msg)
		return waitHagane(), nil
	}
	login := user.Name
	if deleting {
		if err := deleteClusterSPIFFEIDs(ctx, r.Client, user, r.spireServed(), spiffeRoleUser); err != nil {
			return ctrl.Result{}, err
		}
		if controllerutil.ContainsFinalizer(user, userFinalizer) && user.Status.Provisioned {
			resp, err := conn.api.DeleteEnterpriseBotWithResponse(ctx, conn.enterprise, login)
			if err := haganeErr("deleting the bot "+login, resp, err, http.StatusNoContent, http.StatusNotFound); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, user)
	}

	got, err := conn.api.GetEnterpriseBotWithResponse(ctx, conn.enterprise, login)
	if err := haganeErr("reading the bot "+login, got, err, http.StatusOK, http.StatusNotFound); err != nil {
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	display := user.Spec.FullName
	if got.StatusCode() == http.StatusNotFound {
		b := hapi.CreateBot{Login: login}
		if display != "" {
			b.DisplayName = new(display)
		}
		made, err := conn.api.CreateEnterpriseBotWithResponse(ctx, conn.enterprise, b)
		if err := haganeErr("creating the bot "+login, made, err, http.StatusCreated); err != nil {
			r.userNotReady(user, reasonSyncFailed, err.Error())
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(user, nil, corev1.EventTypeNormal, "Created", "Create", "created bot %s in Hagane", login)
	} else if display != "" && got.JSON200.DisplayName != display {
		up, err := conn.api.UpdateEnterpriseBotWithResponse(ctx, conn.enterprise, login, hapi.UpdateBot{DisplayName: new(display)})
		if err := haganeErr("updating the bot "+login, up, err, http.StatusOK); err != nil {
			r.userNotReady(user, reasonSyncFailed, err.Error())
			return ctrl.Result{}, err
		}
	}
	user.Status.Provisioned = true
	if reason, msg, err := r.syncHaganeBotSpiffe(ctx, conn, user); err != nil || reason != "" {
		if reason != "" {
			r.userNotReady(user, reason, msg)
		}
		return ctrl.Result{RequeueAfter: spiffeRecheck}, err
	}

	wake, invalid, err := r.syncHaganeTokens(ctx, conn, user)
	if err != nil {
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	if invalid != nil {
		r.userNotReady(user, invalid.reason, invalid.message)
		return ctrl.Result{RequeueAfter: wake}, nil
	}
	r.userReady(user, "the bot exists in the Hagane "+conn.hagane.Name+"'s enterprise "+conn.enterprise)
	return ctrl.Result{RequeueAfter: wake}, nil
}

// haganeTokenFamily is the bot's live tokens minted for spec token name:
// name-<unix time>.
func haganeTokenFamily(tokens []hapi.WorkloadToken, name string) []hapi.WorkloadToken {
	var out []hapi.WorkloadToken
	for _, t := range tokens {
		if t.Revoked {
			continue
		}
		if rest, ok := strings.CutPrefix(t.Name, name+"-"); ok && rest != "" && strings.Trim(rest, "0123456789") == "" {
			out = append(out, t)
		}
	}
	return out
}

// syncHaganeTokens keeps one live token per spec token, in its Secret,
// replacing it when its scopes or repositories change, when its Secret is
// gone and when it is due, and revoking the one replaced once its grace
// period is over. It returns when to look again, and the tokens whose
// secretTemplate is invalid, which are left as they are.
func (r *UserReconciler) syncHaganeTokens(ctx context.Context, conn *haganeConn, user *hyperv1.User) (time.Duration, *missingCapability, error) {
	login := user.Name
	if len(user.Spec.Tokens) == 0 && len(user.Status.Tokens) == 0 {
		return 0, nil, nil
	}
	list, err := conn.api.ListEnterpriseBotTokensWithResponse(ctx, conn.enterprise, login)
	if err := haganeErr("listing "+login+"'s tokens", list, err, http.StatusOK); err != nil {
		return 0, nil, err
	}
	url := haganeURL(conn.hagane)
	var invalid []string
	now := r.clock()
	var wake time.Duration
	soon := func(d time.Duration) {
		if d > 0 && (wake == 0 || d < wake) {
			wake = d
		}
	}
	revoke := func(id uuid.UUID) error {
		resp, err := conn.api.RevokeEnterpriseBotTokenWithResponse(ctx, conn.enterprise, login, id)
		return haganeErr("revoking a token of "+login, resp, err, http.StatusNoContent, http.StatusNotFound)
	}
	var errs []error
	statuses := make([]hyperv1.AccessTokenStatus, 0, len(user.Spec.Tokens))
	for i := range user.Spec.Tokens {
		t := &user.Spec.Tokens[i]
		var st hyperv1.AccessTokenStatus
		var after time.Duration
		if err := checkTokenTemplate(t, url); err != nil {
			// The token stays as it is: a rotated one would leave the
			// template's keys holding the old token.
			invalid = append(invalid, t.Name+": "+err.Error())
		} else {
			st, after, err = r.syncHaganeToken(ctx, conn, user, t, haganeTokenFamily(list.JSON200.Items, t.Name), now, url, revoke)
			if err != nil {
				errs = append(errs, fmt.Errorf("token %s: %w", t.Name, err))
			}
		}
		if st.HaganeID != "" {
			statuses = append(statuses, st)
		} else if i := slices.IndexFunc(user.Status.Tokens, func(x hyperv1.AccessTokenStatus) bool { return x.Name == t.Name }); i >= 0 {
			statuses = append(statuses, user.Status.Tokens[i])
		}
		soon(after)
	}
	for _, old := range user.Status.Tokens {
		if slices.ContainsFunc(user.Spec.Tokens, func(t hyperv1.AccessToken) bool { return t.Name == old.Name }) {
			continue
		}
		var gone error
		for _, tok := range haganeTokenFamily(list.JSON200.Items, old.Name) {
			gone = errors.Join(gone, revoke(tok.Id))
		}
		if gone == nil {
			gone = r.deleteTokenSecret(ctx, user, old.SecretName)
		}
		if gone != nil {
			errs = append(errs, fmt.Errorf("token %s: %w", old.Name, gone))
			statuses = append(statuses, old)
		}
	}
	if len(statuses) == 0 {
		statuses = nil
	}
	user.Status.Tokens = statuses
	var bad *missingCapability
	if len(invalid) > 0 {
		bad = tokenTemplatesInvalid(invalid)
	}
	return wake, bad, errors.Join(errs...)
}

// syncHaganeToken keeps one spec token, returning its status and when it
// next needs looking at.
func (r *UserReconciler) syncHaganeToken(ctx context.Context, conn *haganeConn, user *hyperv1.User, t *hyperv1.AccessToken,
	family []hapi.WorkloadToken, now time.Time, url string, revoke func(uuid.UUID) error) (hyperv1.AccessTokenStatus, time.Duration, error) {
	secretName := tokenSecretName(user, t)
	scopes, err := haganeScopes(t.Scopes)
	if err != nil {
		return hyperv1.AccessTokenStatus{}, 0, err
	}
	secret := &corev1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: user.Namespace}, secret)
	switch {
	case apierrors.IsNotFound(err):
		secret = nil
	case err != nil:
		return hyperv1.AccessTokenStatus{}, 0, err
	case !metav1.IsControlledBy(secret, user):
		return hyperv1.AccessTokenStatus{}, 0, fmt.Errorf("secret %s exists and doesn't belong to the user", secretName)
	}
	var current *hapi.WorkloadToken
	if secret != nil && len(secret.Data["token"]) > 0 &&
		secret.Annotations[tokenScopesAnnotation] == strings.Join(t.Scopes, ",") &&
		secret.Annotations[tokenRepositoriesAnnotation] == strings.Join(t.Repositories, ",") {
		for i := range family {
			if family[i].Id.String() == secret.Annotations[haganeTokenIDAnnotation] {
				current = &family[i]
			}
		}
	}
	rotation := haganeTokenRotation(t)
	if current == nil || !now.Before(current.CreatedAt.Add(rotation)) {
		b := hapi.CreateWorkloadToken{Name: new(versionedTokenName(t, now)), ExpiresIn: new(int(haganeTokenLife.Seconds()))}
		if scopes != nil {
			b.Scopes = &scopes
		}
		if len(t.Repositories) > 0 {
			b.Repositories = new(slices.Clone(t.Repositories))
		}
		made, err := conn.api.CreateEnterpriseBotTokenWithResponse(ctx, conn.enterprise, user.Name, b)
		if err := haganeErr("creating the token", made, err, http.StatusCreated); err != nil {
			return hyperv1.AccessTokenStatus{}, 0, err
		}
		tok := made.JSON201
		if err := r.writeHaganeTokenSecret(ctx, user, secretName, tok, t, url); err != nil {
			// Don't leave a token no Secret holds.
			return hyperv1.AccessTokenStatus{}, 0, errors.Join(err, revoke(tok.Id))
		}
		family = append(family, hapi.WorkloadToken{Id: tok.Id, Name: tok.Name, CreatedAt: now})
		current = &family[len(family)-1]
	} else if err := r.refreshTokenSecret(ctx, user, secret, t, url); err != nil {
		return hyperv1.AccessTokenStatus{}, 0, fmt.Errorf("writing secret %s: %w", secretName, err)
	}
	// The ones current replaced work for the grace period, then go.
	var errs []error
	wake := current.CreatedAt.Add(rotation).Sub(now)
	grace := current.CreatedAt.Add(haganeTokenGrace(t))
	for _, old := range family {
		if old.Id == current.Id {
			continue
		}
		if now.Before(grace) {
			if d := grace.Sub(now); d < wake {
				wake = d
			}
			continue
		}
		errs = append(errs, revoke(old.Id))
	}
	st := tokenStatus(t, 0, secretName, current.CreatedAt)
	st.HaganeID = current.Id.String()
	st.RotatesAt = &metav1.Time{Time: st.CreatedAt.Add(rotation)}
	return st, wake, errors.Join(errs...)
}

func (r *UserReconciler) writeHaganeTokenSecret(ctx context.Context, user *hyperv1.User, name string,
	tok *hapi.NewWorkloadToken, t *hyperv1.AccessToken, url string) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: user.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if secret.CreationTimestamp.IsZero() {
			secret.Labels = labels(user.Name)
		} else if !metav1.IsControlledBy(secret, user) {
			return fmt.Errorf("secret %s exists and doesn't belong to the user", name)
		}
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[haganeTokenIDAnnotation] = tok.Id.String()
		secret.Annotations[tokenScopesAnnotation] = strings.Join(t.Scopes, ",")
		if len(t.Repositories) > 0 {
			secret.Annotations[tokenRepositoriesAnnotation] = strings.Join(t.Repositories, ",")
		} else {
			delete(secret.Annotations, tokenRepositoriesAnnotation)
		}
		if err := applyTokenSecret(secret, user, t, tokenValues{token: tok.Token, username: user.Name, url: url}); err != nil {
			return err
		}
		return controllerutil.SetControllerReference(user, secret, r.Scheme)
	})
	return err
}

// clock is now, or the tests' Now.
func (r *UserReconciler) clock() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// reconcileHaganePerson provisions a person through the Hagane's SCIM,
// or, on a Hagane with no identity provider, invites them to a local
// account (user_hagane_local.go).
func (r *UserReconciler) reconcileHaganePerson(ctx context.Context, user *hyperv1.User, deleting bool) (ctrl.Result, error) {
	local, err := r.haganePersonIsLocal(ctx, user)
	if err != nil {
		return ctrl.Result{}, err
	}
	if local {
		return r.reconcileHaganeLocal(ctx, user, deleting)
	}
	sc, reason, msg, err := scimFor(ctx, r.Client, user.Spec.Instance, user.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if sc == nil {
		if deleting && (user.Status.ScimID == "" || reason == reasonHaganeNotFound) {
			return ctrl.Result{}, r.removeFinalizer(ctx, user)
		}
		r.userNotReady(user, reason, msg)
		return waitHagane(), nil
	}
	if deleting {
		if user.Status.ScimID != "" {
			// Deactivates the person: they can't sign in, and their
			// tokens and sessions stop.
			if err := sc.deleteUser(ctx, user.Status.ScimID); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, user)
	}
	if user.Spec.LoginName == "" {
		r.userNotReady(user, reasonLoginNameRequired,
			"a person on a Hagane needs spec.loginName: the subject the identity provider "+sc.provider+" signs them in as")
		return ctrl.Result{}, nil
	}
	want := scimUser{
		Schemas: []string{scimUserSchema}, UserName: user.Name, ExternalID: user.Spec.LoginName,
		DisplayName: user.Spec.FullName, Active: true,
	}
	if user.Spec.FullName != "" {
		want.Name = map[string]string{"formatted": user.Spec.FullName}
	}
	if user.Spec.Email != "" {
		want.Emails = []scimEmail{{Value: user.Spec.Email, Primary: true}}
	}

	var have *scimUser
	if user.Status.ScimID != "" {
		have, err = sc.getUser(ctx, user.Status.ScimID)
	} else {
		have, err = sc.findUser(ctx, user.Spec.LoginName)
	}
	if err != nil {
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	switch {
	case have == nil:
		made, err := sc.createUser(ctx, want)
		if err != nil {
			r.userNotReady(user, reasonSyncFailed, err.Error())
			return ctrl.Result{}, err
		}
		user.Status.ScimID = made.ID
		r.Recorder.Eventf(user, nil, corev1.EventTypeNormal, "Created", "Create",
			"provisioned %s in Hagane through %s", user.Name, sc.provider)
	case user.Status.ScimID == "":
		r.userNotReady(user, reasonManagedByIdentityProvider, fmt.Sprintf(
			"%s is already provisioned through %s, by its own SCIM feed or a sign-in; the operator leaves them as they are",
			user.Spec.LoginName, sc.provider))
		return ctrl.Result{}, nil
	case !have.matches(want):
		if _, err := sc.replaceUser(ctx, have.ID, want); err != nil {
			r.userNotReady(user, reasonSyncFailed, err.Error())
			return ctrl.Result{}, err
		}
	}
	user.Status.Provisioned = true
	r.userReady(user, user.Name+" is provisioned in the Hagane "+sc.hagane+" and signs in through "+sc.provider)
	return ctrl.Result{}, nil
}
