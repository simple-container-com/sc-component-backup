// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup/prune"
)

// PruneConfig carries the dependencies of the manual prune endpoint.
type PruneConfig struct {
	Pruner *prune.Pruner
}

// Prune serves `POST /api/v1/projects/{name}/prune`.
//
// Applies the project's retention policy on demand: the way to clear the
// backlog that built up before retention was enforced, and to see what
// the policy would delete before it does. DRY RUN BY DEFAULT — deleting
// a backup is irreversible, so the caller must pass `?dry_run=false`
// explicitly. The response lists every archive judged, so a dry run is
// a complete deletion plan.
func (c *PruneConfig) Prune(w http.ResponseWriter, r *http.Request) {
	if c.Pruner == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "retention pruning is not wired"})
		return
	}
	name := chi.URLParam(r, "name")
	dryRun := r.URL.Query().Get("dry_run") != "false"
	res, err := c.Pruner.Project(r.Context(), name, dryRun)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
