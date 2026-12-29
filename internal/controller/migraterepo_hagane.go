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
	"net/url"
	"strings"

	"github.com/google/uuid"
	hapi "github.com/hyperspike/hagane/client"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// A MigrateRepo on a Hagane: an Org's. From GitHub, GitLab, Gitea or
// Forgejo with an authToken, and not a mirror, it is one of Hagane's
// imports, which brings issues, pull requests and their history: the
// operator makes an import connection for the source, the import, starts
// and finishes it, and deletes the connection. Otherwise it is a pull
// mirror, kept for mirror: true and removed after its first sync.

// haganeImportKind is the import kind of the spec's service, "" for a
// plain Git source.

// reasonMigrationFailed: the migration failed, and isn't retried.
const reasonMigrationFailed = "MigrationFailed"

func haganeImportKind(service string) hapi.ImportSourceKind {
	switch service {
	case "github":
		return hapi.ImportSourceGithub
	case "gitlab":
		return hapi.ImportSourceGitlab
	case Gitea:
		return hapi.ImportSourceGitea
	}
	return ""
}

// importSource splits a repository's URL into the source's https address
// and its path, owner/name (or a GitLab project's whole path).
func importSource(raw string) (host, path string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("url %q isn't an address", raw)
	}
	if u.Scheme != "https" {
		return "", "", errors.New("Hagane imports only from https addresses") //nolint:staticcheck // Hagane is a name
	}
	path = strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	if strings.Count(path, "/") < 1 {
		return "", "", fmt.Errorf("url %q doesn't name a repository, owner/name", raw)
	}
	return u.Scheme + "://" + u.Host, path, nil
}

func (r *MigrateRepoReconciler) reconcileMigrateRepoOnHagane(ctx context.Context, repo *hyperv1.MigrateRepo, org *hyperv1.Org) (ctrl.Result, error) {
	deleting := repo.GetDeletionTimestamp() != nil
	conn, reason, msg, err := haganeFor(ctx, r.Client, org.Spec.Instance, org.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if conn == nil || !org.Status.Provisioned {
		if deleting && (repo.Status.Hagane == nil || reason == reasonHaganeNotFound) {
			return ctrl.Result{}, r.removeFinalizer(ctx, repo)
		}
		if conn != nil {
			reason, msg = "OwnerNotReady", fmt.Sprintf("waiting for org %q to be made in Hagane", org.Name)
		}
		r.setCondition(repo, conditionReady, metav1.ConditionFalse, reason, msg)
		return waitHagane(), nil
	}
	m := &haganeMigration{r: r, conn: conn, repo: repo, owner: org.GiteaName()}
	if deleting {
		if controllerutil.ContainsFinalizer(repo, repoFinalizer) {
			if err := m.delete(ctx); err != nil {
				r.warn(repo, "DeleteFailed", "Delete", err.Error())
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, repo)
	}
	if controllerutil.AddFinalizer(repo, repoFinalizer) {
		if err := r.Update(ctx, repo); err != nil {
			return ctrl.Result{}, err
		}
	}
	if repo.Status.Hagane == nil {
		repo.Status.Hagane = &hyperv1.MigrateRepoHaganeStatus{}
	}
	var done bool
	if haganeImportKind(repo.Spec.Service) != "" && !repo.Spec.Mirror {
		done, err = m.importRepo(ctx)
	} else {
		done, err = m.mirrorRepo(ctx)
	}
	if err != nil {
		reason := reasonSyncFailed
		if _, ok := errors.AsType[*migrationFailed](err); ok {
			reason = reasonMigrationFailed
		}
		r.warn(repo, reason, "Migrate", err.Error())
		r.setCondition(repo, conditionReady, metav1.ConditionFalse, reason, err.Error())
		if reason == reasonMigrationFailed {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	full := m.owner + "/" + repo.Name
	if !done {
		r.setCondition(repo, conditionReady, metav1.ConditionFalse, "Migrating", "migrating "+repo.Spec.URL+" to "+full)
		return waitHagane(), nil
	}
	if !repo.Status.Hagane.Done {
		repo.Status.Hagane.Done = true
		r.Recorder.Eventf(repo, nil, corev1.EventTypeNormal, "Migrated", "Migrate", "migrated %s to %s", repo.Spec.URL, full)
	}
	if err := m.syncSettings(ctx); err != nil {
		r.setCondition(repo, conditionReady, metav1.ConditionFalse, reasonSyncFailed, err.Error())
		return ctrl.Result{}, err
	}
	r.setCondition(repo, conditionReady, metav1.ConditionTrue, "Migrated", full+" exists in the Hagane "+conn.hagane.Name)
	r.setCondition(repo, conditionSynced, metav1.ConditionTrue, reasonSynced, full+" matches the spec")
	return ctrl.Result{}, nil
}

// migrationFailed is a migration Hagane gave up on: retrying won't help.
type migrationFailed struct{ msg string }

func (e *migrationFailed) Error() string { return e.msg }

type haganeMigration struct {
	r     *MigrateRepoReconciler
	conn  *haganeConn
	repo  *hyperv1.MigrateRepo
	owner string
}

func (m *haganeMigration) st() *hyperv1.MigrateRepoHaganeStatus { return m.repo.Status.Hagane }

func (m *haganeMigration) visibility() hapi.Visibility { return haganeVisibility(m.repo.Spec.Private) }

// importRepo moves the import on a step, reporting whether it is done.
func (m *haganeMigration) importRepo(ctx context.Context) (bool, error) {
	ctx, api, ent := ctx, m.conn.api, m.conn.enterprise
	st := m.st()
	if st.Done {
		return true, nil
	}
	if st.Import == "" {
		host, path, err := importSource(m.repo.Spec.URL)
		if err != nil {
			return false, &migrationFailed{err.Error()}
		}
		if st.Connection == "" {
			token, err := m.r.authToken(ctx, m.repo)
			if err != nil {
				return false, err
			}
			name := "forge-operator " + m.repo.Namespace + "/" + m.repo.Name
			if len(name) > 100 {
				name = name[:100]
			}
			made, err := api.CreateImportConnectionWithResponse(ctx, ent, hapi.CreateImportConnection{
				Name: name, Kind: new(haganeImportKind(m.repo.Spec.Service)), Host: new(host),
				Auth: hapi.ImportAuthToken, Token: new(token), Orgs: new([]string{m.owner})})
			if err := haganeErr("making the import connection", made, err, http.StatusCreated); err != nil {
				return false, err
			}
			st.Connection = made.JSON201.Id.String()
		}
		cid, err := uuid.Parse(st.Connection)
		if err != nil {
			return false, err
		}
		made, err := api.CreateImportWithResponse(ctx, m.owner, hapi.CreateImport{ConnectionId: cid,
			Repos: []hapi.CreateImportRepo{{Source: path, Name: new(m.repo.Name), Visibility: new(m.visibility())}}})
		if err := haganeErr("making the import", made, err, http.StatusCreated); err != nil {
			return false, err
		}
		st.Import = made.JSON201.Id.String()
	}
	id, err := uuid.Parse(st.Import)
	if err != nil {
		return false, err
	}
	got, err := api.GetImportWithResponse(ctx, m.owner, id)
	if err := haganeErr("reading the import", got, err, http.StatusOK); err != nil {
		return false, err
	}
	imp := got.JSON200
	if imp.Repos != nil {
		for _, rp := range *imp.Repos {
			if rp.State == hapi.ImportRepoStateFailed {
				return false, &migrationFailed{fmt.Sprintf("importing %s failed: %s; delete and recreate the MigrateRepo to try again",
					rp.Source, rp.Problem)}
			}
		}
	}
	switch imp.State {
	case hapi.ImportStatePlanned:
		resp, err := api.StartImportWithResponse(ctx, m.owner, id)
		return false, haganeErr("starting the import", resp, err, http.StatusOK)
	case hapi.ImportStateImported:
		resp, err := api.FinishImportWithResponse(ctx, m.owner, id)
		return false, haganeErr("finishing the import", resp, err, http.StatusOK)
	case hapi.ImportStateFinished:
		return true, m.dropConnection(ctx)
	case hapi.ImportStateCancelled:
		return false, &migrationFailed{"the import was cancelled; delete and recreate the MigrateRepo to try again"}
	}
	return false, nil
}

// dropConnection deletes the import connection, which holds the token.
func (m *haganeMigration) dropConnection(ctx context.Context) error {
	if m.st() == nil || m.st().Connection == "" {
		return nil
	}
	cid, err := uuid.Parse(m.st().Connection)
	if err == nil {
		resp, err := m.conn.api.DeleteImportConnectionWithResponse(ctx, m.conn.enterprise, cid)
		if err := haganeErr("deleting the import connection", resp, err, http.StatusNoContent, http.StatusNotFound); err != nil {
			return err
		}
	}
	m.st().Connection = ""
	return nil
}

// mirrorRepo makes the repository and its pull mirror, and, unless it is
// to stay a mirror, removes the mirror after its first sync.
func (m *haganeMigration) mirrorRepo(ctx context.Context) (bool, error) {
	api, st, name := m.conn.api, m.st(), m.repo.Name
	if st.Done && !m.repo.Spec.Mirror {
		return true, nil
	}
	got, err := api.GetRepositoryWithResponse(ctx, m.owner, name)
	if err := haganeErr("reading "+m.owner+"/"+name, got, err, http.StatusOK, http.StatusNotFound); err != nil {
		return false, err
	}
	if got.StatusCode() == http.StatusNotFound {
		b := hapi.CreateRepository{Name: name, Visibility: new(m.visibility())}
		if m.repo.Spec.Description != "" {
			b.Description = new(m.repo.Spec.Description)
		}
		made, err := api.CreateOrgRepositoryWithResponse(ctx, m.owner, nil, b)
		if err := haganeErr("creating "+m.owner+"/"+name, made, err, http.StatusCreated); err != nil {
			return false, err
		}
	}
	list, err := api.ListRepoMirrorsWithResponse(ctx, m.owner, name)
	if err := haganeErr("listing the mirrors", list, err, http.StatusOK); err != nil {
		return false, err
	}
	var mirror *hapi.RepoMirror
	for i, mr := range list.JSON200.Items {
		if mr.Id.String() == st.Mirror || (st.Mirror == "" && mr.Direction == hapi.RepoMirrorDirection(hapi.CreateMirrorPull) &&
			mr.Url == m.repo.Spec.URL) {
			mirror = &list.JSON200.Items[i]
		}
	}
	if mirror == nil {
		b := hapi.CreateRepoMirror{Direction: hapi.CreateMirrorPull, Url: m.repo.Spec.URL}
		if m.repo.Spec.AuthToken != nil {
			token, err := m.r.authToken(ctx, m.repo)
			if err != nil {
				return false, err
			}
			b.Secret = new(token)
		}
		made, err := api.CreateRepoMirrorWithResponse(ctx, m.owner, name, b)
		if err := haganeErr("making the pull mirror", made, err, http.StatusCreated); err != nil {
			return false, err
		}
		st.Mirror = made.JSON201.Id.String()
		return m.repo.Spec.Mirror, nil
	}
	st.Mirror = mirror.Id.String()
	if m.repo.Spec.Mirror {
		return true, nil
	}
	if mirror.LastStatus == nil {
		return false, nil
	}
	if *mirror.LastStatus != hapi.MirrorOk {
		return false, &migrationFailed{fmt.Sprintf("fetching %s failed: %s; delete and recreate the MigrateRepo to try again",
			m.repo.Spec.URL, mirror.LastError)}
	}
	resp, err := api.DeleteRepoMirrorWithResponse(ctx, m.owner, name, mirror.Id)
	if err := haganeErr("removing the pull mirror", resp, err, http.StatusNoContent, http.StatusNotFound); err != nil {
		return false, err
	}
	st.Mirror = ""
	return true, nil
}

// syncSettings keeps the description and visibility, as on Gitea.
func (m *haganeMigration) syncSettings(ctx context.Context) error {
	got, err := m.conn.api.GetRepositoryWithResponse(ctx, m.owner, m.repo.Name)
	if err := haganeErr("reading "+m.owner+"/"+m.repo.Name, got, err, http.StatusOK); err != nil {
		return err
	}
	var up hapi.UpdateRepository
	changed := false
	if derefString(got.JSON200.Description) != m.repo.Spec.Description {
		up.Description, changed = new(m.repo.Spec.Description), true
	}
	if v := m.visibility(); got.JSON200.Visibility != v {
		up.Visibility, changed = &v, true
	}
	if !changed {
		return nil
	}
	resp, err := m.conn.api.UpdateRepositoryWithResponse(ctx, m.owner, m.repo.Name, nil, up)
	return haganeErr("updating "+m.owner+"/"+m.repo.Name, resp, err, http.StatusOK)
}

// delete cancels an import that isn't over, drops its connection, and
// deletes the repository.
func (m *haganeMigration) delete(ctx context.Context) error {
	st := m.st()
	if st == nil {
		return nil
	}
	if st.Import != "" && !st.Done {
		if id, err := uuid.Parse(st.Import); err == nil {
			resp, err := m.conn.api.CancelImportWithResponse(ctx, m.owner, id)
			if err := haganeErr("cancelling the import", resp, err, http.StatusOK, http.StatusNotFound,
				http.StatusConflict); err != nil {
				return err
			}
		}
	}
	if err := m.dropConnection(ctx); err != nil {
		return err
	}
	resp, err := m.conn.api.DeleteRepositoryWithResponse(ctx, m.owner, m.repo.Name)
	return haganeErr("deleting "+m.owner+"/"+m.repo.Name, resp, err, http.StatusNoContent, http.StatusAccepted,
		http.StatusNotFound)
}
