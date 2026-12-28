package server

import (
	"net/http"
	"slices"
)

// The narrow right of an API token (0.80). A token for FullZit's actions
// must not be a whole backup operator, who also restores, stops runs and
// reads the agents' logs.

// scopeActions is a token that reads like a viewer and may do only the calls
// of actionRoutes. Its role is operator, so the owner's own role still caps
// it.
const scopeActions = "actions"

// roleChoiceActions is the entry for scopeActions in the role list of a new
// token.
const roleChoiceActions = "actions"

// actionRoutes are the changes a token with scopeActions may make. POST
// /jobs also needs the token's right to create jobs from templates.
var actionRoutes = []string{
	"POST /api/v1/jobs/{id}/run",
	"POST /api/v1/jobs/{id}/test",
	"POST /api/v1/jobs/{id}/check",
	"POST /api/v1/jobs/{id}/enable",
	"POST /api/v1/jobs/{id}/disable",
	"POST /api/v1/jobs",
}

// fileRestoreRoute needs a right of its own (filerestoreapi.go).
const fileRestoreRoute = "POST /api/v1/runs/{id}/files/restore"

// scopedUser applies the scope of a token to a request that needs perm: the
// user it acts as, or false when the scope does not allow the call. It is
// asked in one place (api) and denies what it does not know: a route added
// later, or a scope of a newer console.
func scopedUser(u User, c apiCaller, perm Perm, r *http.Request) (User, bool) {
	scope := c.Scope
	switch {
	case scope == "":
		return u, true
	case scope != scopeActions:
		return u, false
	case perm == PermView && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		// What a viewer reads, and as a viewer: answers show more to
		// higher roles.
		u.Role = "viewer"
		return u, true
	}
	if r.Pattern == fileRestoreRoute {
		return u, c.RestoreFiles
	}
	return u, slices.Contains(actionRoutes, r.Pattern)
}
