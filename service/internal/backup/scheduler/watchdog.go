// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/notify"
)

// WatchdogConfig is the reconcile sweep's wiring.
type WatchdogConfig struct {
	Runs RunStore
	Log  *slog.Logger

	// Events announces each reclaimed run. Nil means notifications are
	// off. A sweep that silently rewrites rows is how a hung worker
	// stayed unreported: the row eventually read `cancelled`, the SPA
	// stopped spinning, and nothing ever said a backup had not
	// happened.
	Events notify.Publisher

	// Now is the clock, injected so tests can pin it.
	Now time.Time

	// Cutoff is the maximum age a non-terminal row may reach before it
	// is reclaimed. Zero defaults to 2h (2× the scheduler's default
	// BackupTimeout — generous headroom for a slow-but-honest run).
	Cutoff time.Duration
}

// ReconcileStuckRuns scans every backup-run row and marks any still in
// `running`/`pending` past the cutoff as FAILED, announcing each one.
//
// Why failed and not cancelled: a run that never reported is not a
// deliberate stop. The worker crashed, was OOM-killed, lost its
// network, or its token expired before it could call back — in every
// one of those cases the database was NOT backed up, which is an error,
// and `cancelled` maps to a warning that operators correctly read as
// "somebody pressed cancel". Distinguishing the two is the whole point:
// a user cancellation is a warning, an unreported run is a failure.
// (api.CancelConfig still writes StatusCancelled, so the operator's own
// cancel keeps its warning severity.)
//
// Call it on every scheduler tick, not only at startup. Lambdas on an
// idle fleet rarely cold-start, so a startup-only sweep can leave a
// hung run unreported for days — which is what it did.
//
// Idempotent: a row already in a terminal state is skipped, so the next
// tick re-sweeping the same history is free, and the notifier dedupes
// the event id anyway. A row with a zero StartedAt is skipped
// (shouldn't happen, but a zero clock would make every row infinitely
// old and reclaim the entire history on first run).
//
// Failures to update individual rows are LOGGED, never returned — a
// Mongo hiccup on one row shouldn't block the sweep for the rest. A row
// whose UPDATE failed is deliberately not announced: the event would
// claim a terminal state that is not in the store.
func ReconcileStuckRuns(ctx context.Context, cfg WatchdogConfig) (reconciled int) {
	if cfg.Runs == nil {
		return 0
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	now := cfg.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := cfg.Cutoff
	if cutoff <= 0 {
		cutoff = 2 * time.Hour
	}

	rows, err := cfg.Runs.ListAllBackups(ctx, 0)
	if err != nil {
		log.Warn("watchdog list runs failed", "err", err)
		return 0
	}

	for _, row := range rows {
		if row.Status != backup.StatusRunning && row.Status != backup.StatusPending {
			continue
		}
		if row.StartedAt.IsZero() {
			continue
		}
		age := now.Sub(row.StartedAt)
		if age < cutoff {
			continue
		}
		row.Status = backup.StatusFailed
		row.FinishedAt = now
		// Names the cause in the operator's own terms, because this
		// string is what lands in the Telegram message and in the SPA
		// row — "no completion reported" is actionable where
		// "interrupted" is not.
		row.Error = fmt.Sprintf(
			"watchdog: no completion reported within %s (worker likely crashed, was killed, or lost its callback credential)",
			age.Round(time.Minute),
		)
		if err := cfg.Runs.UpdateBackup(ctx, row); err != nil {
			log.Warn(
				"watchdog mark failed failed",
				"run_id", row.ID,
				"tenant", row.TenantStack,
				"started_at", row.StartedAt.Format(time.RFC3339),
				"err", err,
			)
			continue
		}
		log.Info(
			"watchdog marked stuck run failed",
			"run_id", row.ID,
			"tenant", row.TenantStack,
			"started_at", row.StartedAt.Format(time.RFC3339),
			"age", age.String(),
		)
		notify.PublishBackupOutcome(ctx, cfg.Events, log, row)
		reconciled++
	}
	return reconciled
}
