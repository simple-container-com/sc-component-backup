// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/notify"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/prune"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
)

// InternalRunCompleteConfig bundles the handler's deps.
type InternalRunCompleteConfig struct {
	// Pruner enforces retention after a successful run. nil disables.
	Pruner *prune.Pruner
	// PruneMode is off | dry-run | enforce (see prune.ParseMode).
	PruneMode prune.Mode
	Runs      scheduler.RunStore

	// Events announces the terminal outcome to sc-component-notifier.
	//
	// Nil is a legitimate "notifications off" — but nil is also what
	// this handler had for its whole life while the in-process path
	// published, and THAT is the gap this field closes. The Fargate
	// worker is the production path for any dump big enough to outlive
	// a Lambda, so every failure of every large database flipped a row
	// to `failed` here and told nobody, while the feature looked wired:
	// the publisher existed, the token was minted, the URL resolved,
	// and the single call site using them was the one an operator was
	// already watching.
	Events notify.Publisher

	// Log is where a publish failure is recorded. Nil → slog.Default().
	Log *slog.Logger
}

// InternalRunCompleteRequest is the body the Fargate worker POSTs on
// exit. The worker is one-shot — exactly one POST per run (dump +
// upload success OR failure). All fields are optional except `status`;
// bytes/s3_path fill in on success, error on failure.
type InternalRunCompleteRequest struct {
	Status  string `json:"status"` // ok | failed
	Bytes   int64  `json:"bytes,omitempty"`
	S3Path  string `json:"s3_path,omitempty"`
	Error   string `json:"error,omitempty"`
	Started string `json:"started,omitempty"` // RFC3339 — optional, for integrity cross-check
}

// InternalRunComplete serves `POST /api/v1/internal/runs/{id}/complete`.
// Called by the Fargate worker when it exits. Service-token authed
// via the same HS256 JWT middleware the SPA uses — the worker's
// token is minted by backup-now (or scheduler-tick) with an `op:
// "worker"` claim scoped to the run's tenant.
//
// 200 on success; 404 if the run id is unknown; 409 if the run is
// already in a terminal state (idempotent — the worker retries after
// a transient network hiccup shouldn't flip the row twice).
//
// The row's Status + FinishedAt + SizeBytes + S3Path + Error are the
// only fields this handler writes — tenant/driver/started/etc. stay
// as backup-now wrote them.
func InternalRunComplete(cfg InternalRunCompleteConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.Runs == nil {
			http.Error(w, `{"error":"run store not wired"}`, http.StatusNotImplemented)
			return
		}
		runID := chi.URLParam(r, "id")
		if runID == "" {
			http.Error(w, `{"error":"run id path param required"}`, http.StatusBadRequest)
			return
		}
		// A worker token completes exactly the run it was minted for
		// (Subject "worker:<runID>"), never another tenant's run.
		if claims := ClaimsFromContext(r.Context()); claims == nil || claims.Op != OpWorker || claims.Subject != "worker:"+runID {
			http.Error(w, `{"error":"token is not the worker credential for this run"}`, http.StatusForbidden)
			return
		}
		var body InternalRunCompleteRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
			return
		}
		switch strings.ToLower(body.Status) {
		case "ok", "failed":
			// OK
		default:
			http.Error(w, `{"error":"status must be ok|failed"}`, http.StatusBadRequest)
			return
		}

		run, err := cfg.Runs.GetBackup(r.Context(), runID)
		if err != nil {
			http.Error(w, `{"error":"run not found"}`, http.StatusNotFound)
			return
		}
		if run.Status != backup.StatusRunning && run.Status != backup.StatusPending {
			// Already terminal — idempotent 200 with the same body shape
			// (worker retried a successful POST after a flaky connection,
			// or the watchdog already reconciled it). Don't flip the row.
			writeJSON(w, http.StatusOK, map[string]string{"run_id": run.ID, "status": string(run.Status), "note": "already terminal"})
			return
		}

		run.FinishedAt = time.Now().UTC()
		if strings.EqualFold(body.Status, "ok") {
			run.Status = backup.StatusSucceeded
			run.S3Path = body.S3Path
			run.SizeBytes = body.Bytes
			run.Error = ""
		} else {
			run.Status = backup.StatusFailed
			if body.Error != "" {
				run.Error = truncateError(body.Error, 512)
			} else {
				run.Error = "worker reported failure (no error detail)"
			}
		}
		if err := cfg.Runs.UpdateBackup(r.Context(), run); err != nil {
			http.Error(w, `{"error":"update failed"}`, http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"run_id": run.ID, "status": string(run.Status)})

		// Announce the outcome. This is the Fargate half of "a failed
		// backup notifies" — the in-process path has published since the
		// notifier shipped; this path had not, which made the whole
		// feature silent for exactly the dumps big enough to need a
		// worker.
		//
		// After the response, and after the status write, for the same
		// two reasons the prune below is: the row must be persisted
		// before anything announces it (an event about a state nobody
		// wrote sends the operator looking for a failed run the SPA
		// still shows as running), and the worker should not wait out a
		// publish timeout for a callback it has already completed.
		// Inline rather than in a goroutine — Lambda freezes the
		// container the moment the handler returns, so a deferred
		// publish silently never happens. WithoutCancel because
		// net/http may cancel the request context once the response is
		// written.
		//
		// The event id is derived from (runID, kind), so the worker
		// retrying a callback it already made cannot double-notify:
		// the second call hits the already-terminal branch above and
		// returns before reaching here, and even if it did not, the
		// notifier dedupes the id for 24h.
		if cfg.Events != nil {
			nctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
			defer cancel()
			notify.PublishBackupOutcome(nctx, cfg.Events, cfg.Log, run)
		}

		// Retention runs here, inside the invocation: Lambda freezes the
		// container the moment the handler returns, so a goroutine would
		// be suspended mid-delete. The run is already persisted, the
		// prune is bounded, and Auto never fails the callback.
		if run.Status == backup.StatusSucceeded && cfg.Pruner != nil {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 60*time.Second)
			defer cancel()
			cfg.Pruner.Auto(pctx, cfg.PruneMode, run.TenantStack, nil)
		}
	})
}

// truncateError clamps the worker-reported error string so a verbose
// mongodump failure doesn't bloat the row past Mongo's 16MB doc cap.
// Mirrors scheduler.truncate but kept local to avoid an export. The
// ellipsis is "…" (3 bytes in UTF-8), so the output is at most `max`
// bytes total.
func truncateError(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const ellipsis = "…"
	if max <= len(ellipsis) {
		return s[:max]
	}
	return s[:max-len(ellipsis)] + ellipsis
}
