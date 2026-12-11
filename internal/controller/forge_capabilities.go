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
	"fmt"
	"strings"

	hyperspikeClient "hyperspike.io/forge-operator/internal/client"
)

// forgeInfo is which forge, at which version, a controller is talking to,
// and what that release can do. Controllers check these capabilities rather
// than versions, and report a condition when one they need is missing.
type forgeInfo struct {
	forgejo bool
	// version is the version as the forge reports it, for messages.
	version string

	// ephemeral: the forge runs ephemeral runners. Gitea from 1.26.2, the
	// oldest the gitea/runner image registers with (1.25 lists queued jobs);
	// Forgejo from 15, which creates ephemeral runners over REST.
	ephemeral bool
	// botType: an account can be made a bot. Gitea 28 sets "type": "Bot"
	// through PATCH /admin/users/{name}; Forgejo 18 sets "is_bot".
	botType bool
	// repoLimitedTokens: an access token can be limited to repositories
	// (CreateAccessTokenOption.repositories). Forgejo from 15; Gitea has none.
	repoLimitedTokens bool
	// adminTokenAPI: an admin token can mint another user's tokens through
	// POST /admin/users/{name}/tokens. Forgejo from 16; Gitea mints them
	// only over basic auth as the admin.
	adminTokenAPI bool
	// audit: the forge keeps an audit log of its own. Gitea from 28;
	// Forgejo has none, and anvil derives one.
	audit bool
	// actionsOIDC: Actions jobs can request an OIDC token signed by the
	// forge. Forgejo from 15; Gitea from 29.
	actionsOIDC bool
}

// Releases that bring a capability, as the forges number them. Gitea
// numbered its releases 1.x until 1.27, then 28 and on.
var (
	giteaEphemeralRunners = forgeVersion{1, 26, 2}
	giteaBotType          = forgeVersion{28, 0, 0}
	giteaAudit            = forgeVersion{28, 0, 0}
	giteaActionsOIDC      = forgeVersion{29, 0, 0}

	forgejoEphemeralRunners = forgeVersion{15, 0, 0}
	forgejoRepoLimitedToken = forgeVersion{15, 0, 0}
	forgejoActionsOIDC      = forgeVersion{15, 0, 0}
	forgejoAdminTokenAPI    = forgeVersion{16, 0, 0}
	forgejoBotType          = forgeVersion{18, 0, 0}
)

// newForgeInfo works out the forge and its capabilities from the version
// its API reports. Forgejo reports its own version with the Gitea version
// it is compatible with appended, as "17.0.2+gitea-1.22.0". A version that
// doesn't parse has no capabilities, so controllers fail closed.
//
// A pre-release or development build counts as the release it leads to:
// 28.0.0-rc1 has Gitea 28's capabilities.
func newForgeInfo(version string) forgeInfo {
	f := forgeInfo{forgejo: strings.Contains(version, "+gitea-"), version: version}
	v, ok := parseVersion(version)
	if !ok {
		return f
	}
	atLeast := func(min forgeVersion) bool { return !v.less(min) }
	if f.forgejo {
		f.ephemeral = atLeast(forgejoEphemeralRunners)
		f.repoLimitedTokens = atLeast(forgejoRepoLimitedToken)
		f.actionsOIDC = atLeast(forgejoActionsOIDC)
		f.adminTokenAPI = atLeast(forgejoAdminTokenAPI)
		f.botType = atLeast(forgejoBotType)
		return f
	}
	f.ephemeral = atLeast(giteaEphemeralRunners)
	f.botType = atLeast(giteaBotType)
	f.audit = atLeast(giteaAudit)
	f.actionsOIDC = atLeast(giteaActionsOIDC)
	return f
}

// detectForge asks the forge for its version and works out what it can do.
func detectForge(h *hyperspikeClient.Client) (forgeInfo, error) {
	v, _, err := h.ServerVersion()
	if err != nil {
		return forgeInfo{}, fmt.Errorf("reading the forge's version: %w", err)
	}
	return newForgeInfo(v), nil
}
