// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// claimsKey is the context key the auth middleware uses to propagate the
// JWT claims to downstream handlers. Private to this package so no caller
// can fabricate claims.
type claimsKey struct{}

// Claims is the shape the plugin's mintJWT (in plugin/internal/compute.go)
// produces. Verified against the HS256 key injected as SERVICE_JWT_SECRET.
type Claims struct {
	// Op is the token's purpose:
	//
	//	"register"  a plugin push-registering one tenant
	//	"operator"  a logged-in human
	//	"scheduler" the deploy template's own timer, firing the tick
	//
	// Checked per route, not just for validity. Every tenant's plugin
	// holds a "register" token, and the scheduler tick spawns an ECS
	// Fargate task per due tenant — so a route that accepted any valid
	// token would let any consumer stack spend money across the whole
	// fleet on demand.
	Op     string `json:"op"`
	Tenant string `json:"tenant"`

	// Project is the consumer's SC project. It picks a tenant op's
	// verification key and is checked against the tenant's binding.
	Project string `json:"project,omitempty"`

	// legacy marks a tenant token accepted with the master key.
	legacy bool

	jwt.RegisteredClaims
}

// Token purposes. Constants because they are compared across two repos
// — the service checks them, the plugin mints them — and a typo on
// either side fails as a 401 with nothing naming the mismatch.
const (
	OpRegister  = "register"
	OpOperator  = "operator"
	OpScheduler = "scheduler"
	// OpWorker is the one-shot dump worker's completion callback
	// credential, minted per run by MintWorkerJWT.
	OpWorker = "worker"
	// OpDeregister retires the one tenant named in the token's sub.
	OpDeregister = "deregister"
)

// SCAuthorizationHeader carries the app JWT when Authorization is taken
// by a platform credential (Cloud Scheduler puts a Google OIDC token
// there). When present it is the only credential considered.
const SCAuthorizationHeader = "X-SC-Authorization"

// SessionCookieName is the HttpOnly cookie the SPA's login flow sets +
// subsequent /api/v1/* calls read. Scoped to sc-component-backup —
// this component is a REUSABLE SC Components template, not forge-fleet
// specific, so the cookie name must not leak fleet branding. A
// deployment that sits alongside another sc-component-* service on the
// same origin is still the common case; keep this name distinct from
// theirs.
const SessionCookieName = "sc_backup_session"

// JWTMiddleware returns a middleware that verifies the HS256 JWT in
// either the `Authorization: Bearer ...` header OR the `sc_backup_session`
// cookie. Cookie form is what the SPA uses after login
// (session_handlers.go); Bearer stays for scheduler-tick / machine
// callers minted by the component plugin.
//
// Rejections (401):
//   - Both header AND cookie missing
//   - Unsigned or wrong-alg token
//   - Signature doesn't verify
//   - Expired (exp < now) or not-yet-valid (nbf > now)
//
// On success, Claims are placed in the request context under claimsKey.
func JWTMiddleware(signingKey []byte) func(http.Handler) http.Handler {
	return KeyedJWTMiddleware(SigningKeys{Tenant: signingKey, AcceptLegacyTenant: true})
}

// KeyedJWTMiddleware is JWTMiddleware with the key chosen per op: see
// SigningKeys.
func KeyedJWTMiddleware(keys SigningKeys) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, ok := tokenFromRequest(r)
			if !ok || raw == "" {
				http.Error(w, "missing or malformed credentials", http.StatusUnauthorized)
				return
			}

			claims, err := keys.parse(raw)
			if err != nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			r = r.WithContext(context.WithValue(r.Context(), claimsKey{}, claims))
			next.ServeHTTP(w, r)
		})
	}
}

// tokenFromRequest reads the HS256 app JWT. Order: X-SC-Authorization,
// then Authorization, then the sc_backup_session cookie. A present
// X-SC-Authorization is exclusive: ok=false when it is malformed, and the
// other transports are never consulted, so a Google OIDC token in
// Authorization can never stand in for a bad app token.
func tokenFromRequest(r *http.Request) (string, bool) {
	if vals := r.Header.Values(SCAuthorizationHeader); len(vals) > 0 {
		if len(vals) != 1 || !strings.HasPrefix(vals[0], "Bearer ") {
			return "", false
		}
		tok := strings.TrimSpace(strings.TrimPrefix(vals[0], "Bearer "))
		return tok, tok != ""
	}
	if authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "Bearer ") {
		return strings.TrimPrefix(authz, "Bearer "), true
	}
	if c, err := r.Cookie(SessionCookieName); err == nil && c.Value != "" {
		return c.Value, true
	}
	return "", true
}

// RequireOp admits a request only when the verified token's op is one of
// ops. Must run after JWTMiddleware. Validity is not authorization: every
// consumer stack holds a register token (BACKUP_TOKEN) and every worker a
// worker token, and neither may reach operator or internal routes.
func RequireOp(ops ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := ClaimsFromContext(r.Context())
			if claims == nil || !slices.Contains(ops, claims.Op) {
				http.Error(w, `{"error":"token op must be one of: `+strings.Join(ops, ", ")+`"}`, http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ClaimsFromContext pulls the verified claims out of the request context.
// Returns nil if the middleware didn't run (shouldn't happen on gated
// routes, but guard defensively).
func ClaimsFromContext(ctx context.Context) *Claims {
	if v, ok := ctx.Value(claimsKey{}).(*Claims); ok {
		return v
	}
	return nil
}
