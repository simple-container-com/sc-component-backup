// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

// TenantsList returns the handler for GET /api/v1/tenants.
//
// Consumed by the embedded SPA. Returns all currently-registered tenants,
// including soft-deleted ones for operator visibility. Operator-only
// (mountAPI). Connection credentials are never returned: passwords become
// "[redacted]" plus "<key>_set", URIs keep the user but lose the password.
func TenantsList(store tenant.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := store.List(r.Context())
		if err != nil {
			slog.Error("tenants list failed", "err", err)
			http.Error(w, "list failed", http.StatusInternalServerError)
			return
		}
		if rows == nil {
			rows = []tenant.Record{}
		}
		for i := range rows {
			res := make([]tenant.Resource, len(rows[i].Resources))
			for j, r := range rows[i].Resources {
				r.Connection = RedactConnection(r.Connection)
				res[j] = r
			}
			rows[i].Resources = res
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tenants": rows,
			"count":   len(rows),
		})
	}
}
