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
// invitation lasts 7 days. One that expires before the person enrolls is
// made again; an enrolled account is never invited again (losing its
// passkey is a reset, which an owner makes in Hagane). Until Hagane lists
// local accounts and their state (LA5), enrolment is seen as the login
// existing (getUser): an invitation makes no account, enrolling does.

const (
	reasonAwaitingEnrolment       = "AwaitingEnrolment"
	reasonLoginTaken              = "LoginTaken"
	reasonLocalAccountsOff        = "LocalAccountsOff"
	reasonLocalAccountsOwnersOnly = "LocalAccountsOwnersOnly"
	reasonPasskeyRequired         = "PasskeyRequired"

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

// reconcileHaganeLocal keeps a person's local account: invited, its link
// in a Secret, invited again when the link expires unused.
func (r *UserReconciler) reconcileHaganeLocal(ctx context.Context, user *hyperv1.User, deleting bool) (ctrl.Result, error) {
	if deleting {
		// Hagane can't yet disable a local account or withdraw an
		// invitation through its API (LA5): the account stays, for an
		// owner to disable in Hagane. The Secret goes with the User.
		if st := user.Status.LocalAccount; st != nil && r.Recorder != nil {
			r.Recorder.Eventf(user, nil, corev1.EventTypeWarning, "LocalAccountKept", "Delete",
				"the local account %s stays in Hagane: an enterprise owner disables it there", user.Name)
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, user)
	}
	conn, reason, msg, err := haganeFor(ctx, r.Client, user.Spec.Instance, user.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if conn == nil {
		r.userNotReady(user, reason, msg)
		return waitHagane(), nil
	}
	login := user.Name
	where := "the Hagane " + conn.hagane.Name + "'s enterprise " + conn.enterprise
	st := user.Status.LocalAccount
	if st != nil && st.EnrolledAt != nil {
		r.userReady(user, login+" is a local account in "+where+", enrolled")
		return ctrl.Result{}, nil
	}

	secretName := haganeInviteSecretName(user)
	secret := &corev1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: user.Namespace}, secret)
	switch {
	case apierrors.IsNotFound(err):
		secret = nil
	case err != nil:
		return ctrl.Result{}, err
	case !metav1.IsControlledBy(secret, user):
		err := fmt.Errorf("secret %s exists and doesn't belong to the user", secretName)
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	// The Secret says the operator invited them, should the status have
	// been lost after it was written.
	invited := st != nil || secret != nil

	got, err := conn.api.GetUserWithResponse(ctx, login)
	if err := haganeErr("reading the user "+login, got, err, http.StatusOK, http.StatusNotFound); err != nil {
		r.userNotReady(user, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	if got.StatusCode() == http.StatusOK {
		if !invited {
			r.userNotReady(user, reasonLoginTaken, fmt.Sprintf(
				"a %s named %s already exists in %s, and the operator didn't invite them; it leaves them as they are",
				got.JSON200.Kind, login, where))
			return ctrl.Result{}, nil
		}
		// Enrolled: the link is used, so it goes.
		if st == nil {
			st = &hyperv1.LocalAccountStatus{}
		}
		st.EnrolledAt = &metav1.Time{Time: r.clock()}
		st.SecretName, st.ExpiresAt = "", nil
		user.Status.LocalAccount = st
		if secret != nil {
			if err := r.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		}
		user.Status.Provisioned = true
		r.Recorder.Eventf(user, nil, corev1.EventTypeNormal, "Enrolled", "Enrol", "%s enrolled their local account", login)
		r.userReady(user, login+" is a local account in "+where+", enrolled")
		return ctrl.Result{}, nil
	}

	now := r.clock()
	if st != nil && st.ExpiresAt != nil && now.Before(st.ExpiresAt.Time) && secret != nil && len(secret.Data[fieldURL]) > 0 {
		r.userNotReady(user, reasonAwaitingEnrolment, awaitingText(login, secretName, st))
		return ctrl.Result{RequeueAfter: min(haganeEnrolPoll, st.ExpiresAt.Sub(now)+time.Second)}, nil
	}
	return r.inviteHaganeLocal(ctx, conn, user, where)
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
			"invited %s to a local account again, the last invitation having expired; the link is in the Secret %s", login, secretName)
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
	case status == http.StatusForbidden && code == "passkey_required":
		return reasonPasskeyRequired, "the enterprise requires a passkey for invitations, which the operator's token can't give; an owner invites them in Hagane, or turns that policy off"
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
