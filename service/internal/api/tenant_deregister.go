// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

// TenantsDeleteByOp serves DELETE /api/v1/tenants/{name}: an operator token
// hard-deletes (operator), a consumer's deregister token retires only its
// own tenant (deregister).
func TenantsDeleteByOp(operator, deregister http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch c := ClaimsFromContext(r.Context()); {
		case c != nil && c.Op == OpOperator:
			operator.ServeHTTP(w, r)
		case c != nil && c.Op == OpDeregister:
			deregister.ServeHTTP(w, r)
		default:
			http.Error(w, `{"error":"token op must be one of: operator, deregister"}`, http.StatusForbidden)
		}
	})
}

// TenantDeregister retires a destroyed consumer. The token's sub must be the
// path's tenant, and its tenant claim, when set, too. The tenant stops being
// scheduled and its DB credentials are dropped; the identifiers that find
// its scoped DB user later (driver, cluster, user, ...) are kept. Backup runs and archives are kept, so retention and operator
// download still work; a restore needs the consumer to register again.
func TenantDeregister(tenants tenant.Store) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		c := ClaimsFromContext(r.Context())
		if name == "" || c == nil || c.Subject != name || (c.Tenant != "" && c.Tenant != name) {
			http.Error(w, `{"error":"a deregister token may only retire its own tenant"}`, http.StatusForbidden)
			return
		}
		rec, ok, err := tenants.Get(r.Context(), name)
		if err != nil {
			http.Error(w, `{"error":"tenant lookup failed"}`, http.StatusInternalServerError)
			return
		}
		if !ok || rec.SoftDeleted {
			http.Error(w, `{"error":"tenant not found"}`, http.StatusNotFound)
			return
		}
		if !tenantProjectAllowed(w, c, rec.Project) {
			return
		}
		if rec.Project == "" {
			rec.Project = c.bindProject()
		}
		for i := range rec.Resources {
			rec.Resources[i].Connection = connectionIdentifiers(rec.Resources[i].Connection)
		}
		if err := tenants.Upsert(r.Context(), rec); err != nil {
			http.Error(w, `{"error":"drop tenant credentials failed"}`, http.StatusInternalServerError)
			return
		}
		if err := tenants.SoftDelete(r.Context(), name); err != nil {
			http.Error(w, `{"error":"deregister tenant failed"}`, http.StatusInternalServerError)
			return
		}
		slog.Info("tenant deregistered", "tenant", name)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tenant": name, "deregistered": true})
	})
}

var connectionIdentifierKeys = []string{"driver", "cluster", "instance", "database", "user", "ip_type"}

// connectionIdentifiers keeps a connection's non-secret identifiers and
// drops everything else (password, uri). The user name embedded in a uri is
// kept as "user".
func connectionIdentifiers(conn map[string]string) map[string]string {
	out := map[string]string{}
	for _, k := range connectionIdentifierKeys {
		if v := conn[k]; v != "" {
			out[k] = v
		}
	}
	if out["user"] == "" {
		if u, err := url.Parse(conn["uri"]); err == nil && u.User != nil && u.User.Username() != "" {
			out["user"] = u.User.Username()
		}
	}
	return out
}
