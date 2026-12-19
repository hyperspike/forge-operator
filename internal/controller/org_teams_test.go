/*
Copyright 2024.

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
	"net/http"
	"time"

	g "code.gitea.io/sdk/gitea"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

var _ = Describe("Org Gitea calls", func() {
	ctx := context.Background()
	const (
		teamsSearch = "GET /api/v1/orgs/acme/teams/search"
		members     = "GET /api/v1/teams/7/members"
		addAlice    = "PUT /api/v1/teams/7/members/alice"
		isAlice     = "GET /api/v1/teams/7/members/alice"
		alice       = "alice"
	)
	// invitePending is Forgejo's answer to adding someone it already invited.
	invitePending := fakeResponse{http.StatusConflict, nil}
	var recorder *events.FakeRecorder

	reconcilerFor := func(f *fakeGitea) *orgSync {
		recorder = events.NewFakeRecorder(20)
		return &orgSync{OrgReconciler: &OrgReconciler{Recorder: recorder}, h: &hclient.Client{Client: f.client()}}
	}
	orgWithTeams := func(teams ...hyperspikeiov1.Team) *hyperspikeiov1.Org {
		return &hyperspikeiov1.Org{ObjectMeta: metav1.ObjectMeta{Name: testOrgName}, Spec: hyperspikeiov1.OrgSpec{Teams: teams}}
	}
	devs := func(members ...string) hyperspikeiov1.Team {
		return hyperspikeiov1.Team{Name: "devs", Permission: "write", Members: members}
	}
	devsInGitea := &g.Team{ID: 7, Name: "devs", Permission: g.AccessModeWrite}
	teamList := func(teams ...*g.Team) fakeResponse {
		return fakeResponse{http.StatusOK, g.TeamSearchResults{OK: true, Data: teams}}
	}
	userList := func(names ...string) fakeResponse {
		users := make([]*g.User, 0, len(names))
		for _, n := range names {
			users = append(users, &g.User{UserName: n})
		}
		return fakeResponse{http.StatusOK, users}
	}

	Describe("reconcileTeams", func() {
		It("deletes a team the spec dropped, but not ones created in the forge or Owners", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch: teamList(&g.Team{ID: 1, Name: giteaOwnersTeam}, &g.Team{ID: 2, Name: "stale"},
					&g.Team{ID: 3, Name: "made-by-hand"}),
				"DELETE /api/v1/teams/2": {http.StatusNoContent, nil},
			})
			defer f.Close()

			org := orgWithTeams()
			org.Status.Teams = []string{"stale"}
			report, err := reconcilerFor(f).reconcileTeams(ctx, org, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(report).To(BeZero())

			w := f.writes()
			Expect(w).To(HaveLen(1))
			Expect(w[0].route).To(Equal("DELETE /api/v1/teams/2"))
			Expect(recorder.Events).To(Receive(ContainSubstring("TeamDeleted")))
			Expect(org.Status.Teams).To(BeEmpty())
		})

		It("manages a declared team that already existed", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch: teamList(devsInGitea, &g.Team{ID: 3, Name: "made-by-hand"}),
				members:     userList(alice),
			})
			defer f.Close()

			org := orgWithTeams(devs(alice))
			_, err := reconcilerFor(f).reconcileTeams(ctx, org, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(f.writes()).To(BeEmpty())
			Expect(org.Status.Teams).To(Equal([]string{"devs"}))
		})

		It("creates a missing team and adds its members", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch:                    teamList(),
				"POST /api/v1/orgs/acme/teams": {http.StatusCreated, devsInGitea},
				members:                        userList(),
				addAlice:                       {http.StatusNoContent, nil},
				isAlice:                        {http.StatusOK, g.User{UserName: alice}},
			})
			defer f.Close()

			report, err := reconcilerFor(f).reconcileTeams(ctx, orgWithTeams(devs(alice)), nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(report).To(BeZero())

			w := f.writes()
			Expect(w).To(HaveLen(2))
			Expect(w[0].route).To(Equal("POST /api/v1/orgs/acme/teams"))
			Expect(w[0].body).To(HaveKeyWithValue("permission", "write"))
			Expect(w[1].route).To(Equal(addAlice))
		})

		It("leaves a team that already matches the spec alone", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch: teamList(devsInGitea),
				members:     userList(alice),
			})
			defer f.Close()

			report, err := reconcilerFor(f).reconcileTeams(ctx, orgWithTeams(devs(alice)), nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(report).To(BeZero())
			Expect(f.writes()).To(BeEmpty())
		})

		It("edits a team whose settings drifted", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch:             teamList(&g.Team{ID: 7, Name: "devs", Permission: g.AccessModeRead}),
				"PATCH /api/v1/teams/7": {http.StatusOK, devsInGitea},
				members:                 userList(),
			})
			defer f.Close()

			_, err := reconcilerFor(f).reconcileTeams(ctx, orgWithTeams(devs()), nil)
			Expect(err).NotTo(HaveOccurred())

			w := f.writes()
			Expect(w).To(HaveLen(1))
			Expect(w[0].route).To(Equal("PATCH /api/v1/teams/7"))
			Expect(w[0].body).To(HaveKeyWithValue("permission", "write"))
		})

		It("reports members that don't exist in Gitea instead of failing", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch: teamList(devsInGitea),
				members:     userList("bob"),
				addAlice:    {http.StatusNoContent, nil},
				isAlice:     {http.StatusOK, g.User{UserName: alice}},
				// "ghost" has no route, so the fake answers 404 like Gitea does
				// for an unknown user.
				"DELETE /api/v1/teams/7/members/bob": {http.StatusNoContent, nil},
			})
			defer f.Close()

			report, err := reconcilerFor(f).reconcileTeams(ctx, orgWithTeams(devs(alice, "ghost")), nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(report.missing).To(ConsistOf(`team "devs": user "ghost" does not exist in Gitea`))
			Expect(report.invited).To(BeEmpty())

			writes := f.writes()
			routes := make([]string, 0, len(writes))
			for _, w := range writes {
				routes = append(routes, w.route)
			}
			Expect(routes).To(ConsistOf(
				addAlice,
				"PUT /api/v1/teams/7/members/ghost",
				"DELETE /api/v1/teams/7/members/bob",
			))
			Expect(recorder.Events).To(Receive(And(ContainSubstring("MembersUpdated"), ContainSubstring("added [alice], removed [bob]"))))
		})

		// Forgejo's [service] ADD_MEMBERS_BY_INVITATIONS answers 204 but
		// only invites someone who isn't in the org yet.
		It("reports a member Forgejo invited instead of adding", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch: teamList(devsInGitea),
				members:     userList(),
				addAlice:    {http.StatusNoContent, nil},
				// No GET route for alice: she isn't a member.
			})
			defer f.Close()

			report, err := reconcilerFor(f).reconcileTeams(ctx, orgWithTeams(devs(alice)), nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(report.missing).To(BeEmpty())
			Expect(report.invited).To(ConsistOf(`team "devs": user "alice" is invited and joins once they accept`))
			Expect(recorder.Events).To(Receive(And(ContainSubstring("MembersInvited"), ContainSubstring("invited [alice]"))))
			Expect(recorder.Events).NotTo(Receive())
		})

		It("waits on a pending invitation instead of failing on Forgejo's 409", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch: teamList(devsInGitea),
				members:     userList(),
				addAlice:    invitePending,
			})
			defer f.Close()

			report, err := reconcilerFor(f).reconcileTeams(ctx, orgWithTeams(devs(alice)), nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(report.invited).To(ConsistOf(`team "devs": user "alice" is invited and joins once they accept`))
			// The invitation went out on an earlier reconcile.
			Expect(recorder.Events).NotTo(Receive())
		})

		It("fails on Gitea errors other than a missing user", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch: teamList(devsInGitea),
				members:     userList(),
				addAlice:    {http.StatusInternalServerError, map[string]string{"message": "boom"}},
			})
			defer f.Close()

			_, err := reconcilerFor(f).reconcileTeams(ctx, orgWithTeams(devs(alice)), nil)
			Expect(err).To(MatchError(ContainSubstring(`team "devs": adding "alice"`)))
		})
	})

	Describe("syncTeams", func() {
		It("leaves TeamsSynced False, without a warning, while an invitation is pending", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch: teamList(devsInGitea),
				members:     userList(),
				addAlice:    invitePending,
			})
			defer f.Close()

			s := reconcilerFor(f)
			s.Client = k8sClient
			org := orgWithTeams(devs(alice))
			res, err := s.syncTeams(ctx, s, org)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(time.Minute))

			c := meta.FindStatusCondition(org.Status.Conditions, conditionTeamsSynced)
			Expect(c).NotTo(BeNil())
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			Expect(c.Reason).To(Equal("MembersInvited"))
			Expect(c.Message).To(ContainSubstring(`user "alice" is invited`))
			Expect(recorder.Events).NotTo(Receive())
		})

		It("warns of a missing member while an invitation is pending", func() {
			f := newFakeGitea(map[string]fakeResponse{
				teamsSearch: teamList(devsInGitea),
				members:     userList(),
				addAlice:    invitePending,
				// "ghost" has no route, so the fake answers 404.
			})
			defer f.Close()

			s := reconcilerFor(f)
			s.Client = k8sClient
			org := orgWithTeams(devs(alice, "ghost"))
			meta.SetStatusCondition(&org.Status.Conditions, metav1.Condition{
				Type: conditionTeamsSynced, Status: metav1.ConditionFalse, Reason: "MembersInvited",
			})
			res, err := s.syncTeams(ctx, s, org)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(30 * time.Second))
			Expect(meta.FindStatusCondition(org.Status.Conditions, conditionTeamsSynced).Reason).To(Equal("MemberNotFound"))
			Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning"), ContainSubstring("MemberNotFound"))))
		})
	})

	Describe("upsertOrg", func() {
		gitea := &hyperspikeiov1.Forge{}

		It("creates a missing org", func() {
			f := newFakeGitea(map[string]fakeResponse{
				"POST /api/v1/orgs": {http.StatusCreated, g.Organization{Name: testOrgName}},
			})
			defer f.Close()

			created, updated, err := reconcilerFor(f).upsertOrg(orgWithTeams(), gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(created).To(BeTrue())
			Expect(updated).To(BeFalse())
		})

		It("treats an unset visibility as private rather than editing every reconcile", func() {
			f := newFakeGitea(map[string]fakeResponse{
				"GET /api/v1/orgs/acme": {http.StatusOK, g.Organization{Name: testOrgName, Visibility: "private"}},
			})
			defer f.Close()

			created, updated, err := reconcilerFor(f).upsertOrg(orgWithTeams(), gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(created || updated).To(BeFalse())
			Expect(f.writes()).To(BeEmpty())
		})

		It("edits an org whose settings drifted", func() {
			f := newFakeGitea(map[string]fakeResponse{
				"GET /api/v1/orgs/acme":   {http.StatusOK, g.Organization{Name: testOrgName, Visibility: "private", Description: "old"}},
				"PATCH /api/v1/orgs/acme": {http.StatusOK, g.Organization{Name: testOrgName}},
			})
			defer f.Close()
			org := orgWithTeams()
			org.Spec.Description = "new"

			_, updated, err := reconcilerFor(f).upsertOrg(org, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated).To(BeTrue())
		})
	})
})
