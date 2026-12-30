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
	"time"

	hapi "github.com/hyperspike/hagane/client"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// A person on a Hagane with no identity provider is a local account
// (Hagane's docs/design/local-accounts.md): the operator invites them
// (inviteLocalAccount) and writes the one-time link to the Secret
// <user>-invite, which the User owns, for whoever onboards them to pass
// on; Hagane mails it too when it has mail and the User has an email. An
// invitation lasts 7 days. The operator follows the account through
// getLocalAccount: invited, enrolled or disabled, or 404 for neither. One
// whose invitation expires, or is withdrawn, before the person enrolls is
// invited again; an enrolled account is never invited again (losing its
// passkey is a reset, which an owner makes in Hagane), nor is one an
// owner disabled or deleted.
//
// The operator's token is the enterprise's service account (Hagane's
// "Service accounts"), so it may invite someone who won't be an owner even
// while the enterprise requires passkeys. Disabling isn't exempt: deleting
// the User of an enrolled account disables it (keeping its data, and its
// seat for an owner to free), and while passkeys are required Hagane
// refuses that to a token, so the account is left enabled, with a warning,
// for an owner to disable in Hagane. Deleting the User of an account still
// invited revokes the invitation.

const (
	reasonAwaitingEnrolment       = "AwaitingEnrolment"
	reasonLoginTaken              = "LoginTaken"
	reasonLocalAccountsOff        = "LocalAccountsOff"
	reasonLocalAccountsOwnersOnly = "LocalAccountsOwnersOnly"
	reasonLocalAccountDisabled    = "LocalAccountDisabled"
	reasonLocalAccountDeleted     = "LocalAccountDeleted"
	// reasonPasskeyRequired is the warning when Hagane refuses the
	// operator's token what needs an owner's passkey: disabling an
	// account whose User was deleted, while passkeys are required.
	reasonPasskeyRequired = "PasskeyRequired"
	// reasonLocalAccountKept is the warning when Hagane refuses to
	// disable it for another reason, such as its being the last owner.
	reasonLocalAccountKept = "LocalAccountKept"

	haganeInviteExpiresAnnotation = "hyperspike.io/hagane-invitation-expires"
	fieldLogin                    = "login"
	fieldExpiresAt                = "expiresAt"

	// haganeEnrolPoll is how often an open invitation is looked at, to
	// see the person enrolled; haganeLocalRetry is how soon a refused one
	// is tried again, since what refused it is changed in Hagane.
	haganeEnrolPoll  = 10 * time.Minute
	haganeLocalRetry = 30 * time.Minute
)

func haganeInviteSecretName(user *hyperv1.User) string { return user.Name + "-invite" }

// haganePersonIsLocal is whether a person's User is a local account: one
// the operator invited stays one, and otherwise a person is one on a
// Hagane with no identity provider. A Hagane that isn't there is SCIM's
// path, which says so.
func (r *UserReconciler) haganePersonIsLocal(ctx context.Context, user *hyperv1.User) (bool, error) {
	if user.Status.LocalAccount != nil {
		return true, nil
	}
	key := client.ObjectKey{Name: user.Spec.Instance.Name, Namespace: user.Spec.Instance.Namespace}
	if key.Namespace == "" {
		key.Namespace = user.Namespace
	}
	h := &hyperv1.Hagane{}
	if err := r.Get(ctx, key, h); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return haganeScimProvider(h) == "", nil
}

// problemCode is a Hagane problem's code, such as passkey_required.
func problemCode(body []byte) string {
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &p)
	return p.Code
}

// inviteSecret is the User's invitation Secret, nil if there is none.
func (r *UserReconciler) inviteSecret(ctx context.Context, user *hyperv1.User) (*corev1.Secret, error) {
	name := haganeInviteSecretName(user)
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: user.Namespace}, secret)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case !metav1.IsControlledBy(secret, user):
		return nil, fmt.Errorf("secret %s exists and doesn't belong to the user", name)
	}
	return secret, nil
}

// reconcileHaganeLocal keeps a person's local account: invited, its link
// in a Secret, invited again when the link expires or is withdrawn
// unused; and on delete, its invitation revoked or the account disabled.
func (r *UserReconciler) reconcileHaganeLocal(ctx context.Context, user *hyperv1.User, deleting bool) (ctrl.Result, error) {
	if deleting && !controllerutil.ContainsFinalizer(user, userFinalizer) {
		return ctrl.Result{}, nil
	}
	secret, err := r.inviteSecret(ctx, user)
	if err != nil {
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	st := user.Status.LocalAccount
	// The Secret says the operator invited them, should the status have
	// been lost after it was written.
	invited := st != nil || secret != nil

	conn, reason, msg, err := haganeFor(ctx, r.Client, user.Spec.Instance, user.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if conn == nil {
		if deleting && (!invited || reason == reasonHaganeNotFound) {
			return ctrl.Result{}, r.removeFinalizer(ctx, user)
		}
		r.userNotReady(user, reason, msg)
		return waitHagane(), nil
	}
	login := user.Name
	where := "the Hagane " + conn.hagane.Name + "'s enterprise " + conn.enterprise

	got, err := conn.api.GetLocalAccountWithResponse(ctx, conn.enterprise, login)
	if err := haganeErr("reading the local account "+login, got, err, http.StatusOK, http.StatusNotFound); err != nil {
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	var state *hapi.LocalAccountState
	if got.StatusCode() == http.StatusOK {
		state = got.JSON200
	}
	if deleting {
		if invited && state != nil {
			if err := r.retireHaganeLocal(ctx, conn, user, state); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, user)
	}
	return r.followHaganeLocal(ctx, conn, user, secret, state, invited, where)
}

// followHaganeLocal acts on the account's state in Hagane (nil for
// none): waits for an open invitation, invites again one withdrawn or
// expired, and records enrolment, disabling and deletion.
func (r *UserReconciler) followHaganeLocal(ctx context.Context, conn *haganeConn, user *hyperv1.User, secret *corev1.Secret,
	state *hapi.LocalAccountState, invited bool, where string) (ctrl.Result, error) {
	login, st := user.Name, user.Status.LocalAccount
	if state != nil && !invited {
		what := "a local account"
		if state.State == hapi.LocalAccountInvited {
			what = "an open invitation to a local account"
		}
		r.userNotReady(user, reasonLoginTaken, fmt.Sprintf(
			"%s named %s already exists in %s, and the operator didn't make it; it leaves it as it is", what, login, where))
		return ctrl.Result{}, nil
	}
	now := r.clock()
	switch {
	case state == nil && st != nil && st.EnrolledAt != nil:
		// An owner deleted the account in Hagane: its login stays taken
		// until the purge, and the operator doesn't make it again.
		r.userNotReady(user, reasonLocalAccountDeleted, fmt.Sprintf(
			"the local account %s was deleted in %s; the operator doesn't invite it again: delete the User", login, where))
		return ctrl.Result{}, nil
	case state == nil:
		// Never invited, or the invitation was withdrawn, or expired and
		// went: invite.
		return r.inviteHaganeLocal(ctx, conn, user, where)
	case state.State == hapi.LocalAccountEnrolled || state.State == hapi.LocalAccountStateDisabled:
		if err := r.markHaganeEnrolled(ctx, user, secret, now); err != nil {
			return ctrl.Result{}, err
		}
		if state.State == hapi.LocalAccountStateDisabled {
			r.userNotReady(user, reasonLocalAccountDisabled, fmt.Sprintf(
				"the local account %s is disabled in %s; an enterprise owner enables it there", login, where))
			return ctrl.Result{}, nil
		}
		r.userReady(user, login+" is a local account in "+where+", enrolled")
		return ctrl.Result{}, nil
	}

	// Invited: wait for them while the link is good.
	inv := state.Invitation
	if inv != nil && !inv.Expired && now.Before(inv.ExpiresAt) && secret != nil && len(secret.Data[fieldURL]) > 0 {
		if st == nil {
			st = &hyperv1.LocalAccountStatus{SecretName: secret.Name, InvitedAt: &metav1.Time{Time: inv.CreatedAt}, Invitations: 1}
		}
		st.ExpiresAt = &metav1.Time{Time: inv.ExpiresAt}
		user.Status.LocalAccount = st
		r.userNotReady(user, reasonAwaitingEnrolment, awaitingText(login, secret.Name, st))
		return ctrl.Result{RequeueAfter: min(haganeEnrolPoll, inv.ExpiresAt.Sub(now)+time.Second)}, nil
	}
	return r.inviteHaganeLocal(ctx, conn, user, where)
}

// markHaganeEnrolled records the account enrolled, once, and drops the
// used link.
func (r *UserReconciler) markHaganeEnrolled(ctx context.Context, user *hyperv1.User, secret *corev1.Secret, now time.Time) error {
	st := user.Status.LocalAccount
	if st == nil {
		st = &hyperv1.LocalAccountStatus{}
	}
	first := st.EnrolledAt == nil
	if first {
		st.EnrolledAt = &metav1.Time{Time: now}
	}
	st.SecretName, st.ExpiresAt = "", nil
	user.Status.LocalAccount = st
	if secret != nil {
		if err := r.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	user.Status.Provisioned = true
	if first {
		r.Recorder.Eventf(user, nil, corev1.EventTypeNormal, "Enrolled", "Enrol", "%s enrolled their local account", user.Name)
	}
	return nil
}

// retireHaganeLocal is the deleted User's account let go: an open
// invitation revoked, an enrolled account disabled. Disabling keeps the
// account's data, and its seat until an owner deletes it. Hagane refuses
// the operator's token the disabling while the enterprise requires
// passkeys; then the account stays enabled, with a warning, rather than
// the User being held forever.
func (r *UserReconciler) retireHaganeLocal(ctx context.Context, conn *haganeConn, user *hyperv1.User, state *hapi.LocalAccountState) error {
	login := user.Name
	switch state.State {
	case hapi.LocalAccountInvited:
		if state.Invitation == nil {
			return nil
		}
		resp, err := conn.api.RevokeLocalInvitationWithResponse(ctx, conn.enterprise, state.Invitation.Id)
		if err := haganeErr("revoking "+login+"'s invitation", resp, err, http.StatusNoContent, http.StatusNotFound); err != nil {
			return err
		}
		r.Recorder.Eventf(user, nil, corev1.EventTypeNormal, "InvitationRevoked", "Delete",
			"revoked the invitation to the local account %s", login)
	case hapi.LocalAccountEnrolled:
		resp, err := conn.api.DisableLocalAccountWithResponse(ctx, conn.enterprise, login)
		if err != nil {
			return haganeErr("disabling the local account "+login, resp, err)
		}
		switch code := problemCode(resp.Body); {
		case resp.StatusCode() == http.StatusOK, resp.StatusCode() == http.StatusNotFound:
			r.Recorder.Eventf(user, nil, corev1.EventTypeNormal, "Disabled", "Delete",
				"disabled the local account %s in Hagane; it keeps its data, and an enterprise owner deletes it there", login)
		case resp.StatusCode() == http.StatusForbidden && code == "passkey_required",
			resp.StatusCode() == http.StatusConflict:
			// passkey_required: the enterprise requires passkeys, and
			// disabling has no service-account exemption. 409: the
			// enterprise's last owner, which the operator never invites.
			why := reasonLocalAccountKept
			if code == "passkey_required" {
				why = reasonPasskeyRequired
			}
			r.Recorder.Eventf(user, nil, corev1.EventTypeWarning, why, "Delete",
				"the local account %s stays enabled in Hagane: it refused to disable it (%s); an enterprise owner disables it there",
				login, problemDetail(resp.Body))
		default:
			return haganeErr("disabling the local account "+login, resp, nil, http.StatusOK)
		}
	}
	return nil
}

// inviteHaganeLocal makes an invitation, the first or one replacing an
// expired or lost one, and writes its link to the Secret.
func (r *UserReconciler) inviteHaganeLocal(ctx context.Context, conn *haganeConn, user *hyperv1.User, where string) (ctrl.Result, error) {
	login, secretName, st, now := user.Name, haganeInviteSecretName(user), user.Status.LocalAccount, r.clock()
	b := hapi.InviteLocalAccount{Login: login}
	if user.Spec.FullName != "" {
		b.Name = new(user.Spec.FullName)
	}
	if user.Spec.Email != "" {
		b.Email = new(user.Spec.Email)
	}
	made, err := conn.api.InviteLocalAccountWithResponse(ctx, conn.enterprise, b)
	if err != nil {
		err = haganeErr("inviting "+login, made, err, http.StatusCreated)
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	if refused, text := localRefusal(made.StatusCode(), problemCode(made.Body)); refused != "" {
		r.userNotReady(user, refused, fmt.Sprintf("%s can't be invited to a local account in %s: %s (%s)",
			login, where, text, problemDetail(made.Body)))
		return ctrl.Result{RequeueAfter: haganeLocalRetry}, nil
	}
	if err := haganeErr("inviting "+login, made, nil, http.StatusCreated); err != nil {
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	inv := made.JSON201
	if err := r.writeHaganeInviteSecret(ctx, user, secretName, inv); err != nil {
		// The invitation stands with no Secret holding its link; the next
		// one replaces it.
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	again := st != nil && st.Invitations > 0
	if st == nil {
		st = &hyperv1.LocalAccountStatus{}
	}
	st.SecretName = secretName
	st.InvitedAt = &metav1.Time{Time: now}
	st.ExpiresAt = &metav1.Time{Time: inv.ExpiresAt}
	st.Mailed = inv.Mailed
	st.Invitations++
	user.Status.LocalAccount = st
	if again {
		r.Recorder.Eventf(user, nil, corev1.EventTypeNormal, "Reinvited", "Invite",
			"invited %s to a local account again, the last invitation having expired or been withdrawn; the link is in the Secret %s", login, secretName)
	} else {
		r.Recorder.Eventf(user, nil, corev1.EventTypeNormal, "Invited", "Invite",
			"invited %s to a local account in Hagane; the link is in the Secret %s", login, secretName)
	}
	r.userNotReady(user, reasonAwaitingEnrolment, awaitingText(login, secretName, st))
	return ctrl.Result{RequeueAfter: haganeEnrolPoll}, nil
}

// localRefusal is the reason for an invitation Hagane refused for what
// only Hagane's owners can change, with what to do, or "" for another
// answer.
func localRefusal(status int, code string) (string, string) {
	switch {
	case status == http.StatusConflict && code == "taken":
		return reasonLoginTaken, "the name is taken by a user, bot, agent or org"
	case status == http.StatusConflict && code == "local_accounts_off":
		return reasonLocalAccountsOff, "the enterprise's local accounts are off; an owner turns them on in Hagane"
	case status == http.StatusConflict && code == "owners_only":
		return reasonLocalAccountsOwnersOnly, "the enterprise's local accounts are for its owners only; add an identity provider to spec.identityProviders, or have an owner allow them for everyone"
	}
	return "", ""
}

func awaitingText(login, secretName string, st *hyperv1.LocalAccountStatus) string {
	text := fmt.Sprintf("%s is invited to a local account: the link is in the Secret %s, until %s", login, secretName,
		st.ExpiresAt.UTC().Format(time.RFC3339))
	if st.Mailed {
		text += ", and was mailed to them"
	}
	return text
}

func (r *UserReconciler) writeHaganeInviteSecret(ctx context.Context, user *hyperv1.User, name string, inv *hapi.LocalInvitation) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: user.Namespace}}
	expires := inv.ExpiresAt.UTC().Format(time.RFC3339)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if secret.CreationTimestamp.IsZero() {
			secret.Labels = labels(user.Name)
		} else if !metav1.IsControlledBy(secret, user) {
			return fmt.Errorf("secret %s exists and doesn't belong to the user", name)
		}
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[haganeInviteExpiresAnnotation] = expires
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{fieldURL: []byte(inv.Url), fieldLogin: []byte(inv.Login), fieldExpiresAt: []byte(expires)}
		return controllerutil.SetControllerReference(user, secret, r.Scheme)
	})
	return err
}
