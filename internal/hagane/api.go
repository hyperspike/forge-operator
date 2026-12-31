package hagane

import hapi "github.com/hyperspike/hagane/client"

// API is Hagane's generated client, which the controllers of Users, Orgs,
// Repos and MigrateRepos call as the operator's enterprise bot.
type API = hapi.ClientWithResponses
