// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"log/slog"

	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

// keepPendingResources carries over existing resources whose cluster is a
// uses: entry the plugin had not processed yet, unless the incoming record
// already has that cluster. A partial discovery then never drops a
// database that a previous deploy registered.
func keepPendingResources(incoming, existing []tenant.Resource, pending []string) []tenant.Resource {
	isPending := make(map[string]bool, len(pending))
	for _, p := range pending {
		isPending[p] = true
	}
	have := map[string]bool{}
	for _, r := range incoming {
		have[r.Connection["cluster"]] = true
	}
	out := append([]tenant.Resource(nil), incoming...)
	for _, r := range existing {
		c := r.Connection["cluster"]
		if c != "" && isPending[c] && !have[c] {
			slog.Warn("tenants register: keeping a resource whose uses: entry was not processed yet",
				"cluster", c, "resource", r.Name)
			out = append(out, r)
			have[c] = true
		}
	}
	return out
}
