// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notify

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
)

// This file is the ONE place a terminal backup run becomes an event.
//
// It lives here rather than on the scheduler because three code paths
// reach a terminal status and each of them must announce it identically:
//
//   - scheduler.RunOnce           — the in-process dump (deployTo: single)
//   - api.InternalRunComplete     — the Fargate worker's exit callback
//   - scheduler.ReconcileStuckRuns — the watchdog, for a worker that
//     never called back at all
//
// Only the first of those published before. The Fargate path is the
// PRODUCTION path for big dumps, so every failure of every large
// database went unannounced while the feature looked wired: the
// publisher existed, the token was minted, the URL resolved, and the
// one call site that used them was the one an operator was watching
// anyway. A second copy of the event-shape logic per call site is how
// that becomes three subtly different messages instead, so the shape
// is defined once and the call sites are one line each.

// BackupOutcomeEvent builds the event announcing a terminal backup run.
//
// ok is false for a non-terminal status — there is no outcome to
// announce yet, and emitting here would page the operator at the START
// of every backup.
//
// link is the operator-tappable deep link, or "" when the service does
// not know its own public URL (legitimate: a component with no ingress
// still backs up). Callers get it from Publisher.RunLink.
func BackupOutcomeEvent(run backup.BackupRun, link string) (Event, bool) {
	var kind, severity, title string
	switch run.Status {
	case backup.StatusFailed:
		kind, severity = KindBackupFailed, SeverityError
		title = fmt.Sprintf("Backup failed: %s/%s", run.TenantStack, run.ResourceName)
	case backup.StatusCancelled:
		// A cancellation is deliberate — an operator pressed cancel — so
		// it is a warning rather than an error, but still actionable,
		// which is why it is not info. A run the WATCHDOG reclaims is
		// not this case: it is a failure, and the watchdog marks it
		// StatusFailed precisely so it does not land here. See the
		// severity note in events.go.
		kind, severity = KindBackupCancelled, SeverityWarning
		title = fmt.Sprintf("Backup cancelled: %s/%s", run.TenantStack, run.ResourceName)
	case backup.StatusSucceeded:
		// Emitted at info, which every channel's default minSeverity
		// (warning) drops. That is intended: an operator who wants a
		// green heartbeat lowers one channel's minimum, and everyone
		// else is not paged about success.
		kind, severity = KindBackupSucceeded, SeverityInfo
		title = fmt.Sprintf("Backup succeeded: %s/%s", run.TenantStack, run.ResourceName)
	default:
		return Event{}, false
	}

	at := run.FinishedAt
	if at.IsZero() {
		at = time.Now().UTC()
	}

	return Event{
		ID:       BackupRunEventID(run.ID, kind),
		Source:   run.TenantStack,
		Kind:     kind,
		Severity: severity,
		Subject:  run.TenantStack + "/" + run.ResourceName,
		Title:    title,
		Body:     BackupEventBody(run),
		URL:      link,
		At:       at,
		Labels: map[string]string{
			"tenant":   run.TenantStack,
			"resource": run.ResourceName,
			"driver":   run.Driver,
			"runId":    run.ID,
		},
	}, true
}

// PublishBackupOutcome announces one terminal backup run, or does
// nothing at all.
//
// Errors are logged, never returned. A backup that succeeded must not
// be reported as failed because Telegram was slow, and a backup that
// failed has already failed — turning a notification error into a
// second failure would only obscure the first. The log line is the
// operator's trail, and the notifier's own delivery rows are the
// durable record of what happened after this POST.
//
// Call it AFTER the terminal status is persisted. An event about a
// state that was never written is worse than no event: the operator
// goes looking for a failed run that the SPA says is still running.
func PublishBackupOutcome(ctx context.Context, p Publisher, log *slog.Logger, run backup.BackupRun) {
	if p == nil || !p.Enabled() {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	ev, ok := BackupOutcomeEvent(run, p.RunLink("/#/runs/"+run.ID))
	if !ok {
		return
	}
	if err := p.Publish(ctx, ev); err != nil {
		log.Error("publish backup outcome", "err", err, "runId", run.ID, "kind", ev.Kind)
	}
}

// BackupEventBody renders the human-readable half of the message.
func BackupEventBody(run backup.BackupRun) string {
	var b strings.Builder
	fmt.Fprintf(&b, "driver: %s\n", run.Driver)
	if !run.StartedAt.IsZero() && !run.FinishedAt.IsZero() {
		fmt.Fprintf(&b, "duration: %s\n", run.FinishedAt.Sub(run.StartedAt).Round(time.Second))
	}
	if run.TriggerSource != "" {
		fmt.Fprintf(&b, "trigger: %s\n", run.TriggerSource)
	}
	if run.SizeBytes > 0 {
		fmt.Fprintf(&b, "size: %d bytes\n", run.SizeBytes)
	}
	if run.S3Path != "" {
		fmt.Fprintf(&b, "archive: %s\n", run.S3Path)
	}
	if run.Error != "" {
		// Already truncated to 512 at the status write; repeated here
		// because the operator reading a Telegram message has no other
		// view of it.
		fmt.Fprintf(&b, "error: %s\n", run.Error)
	}
	return b.String()
}
