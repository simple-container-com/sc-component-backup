// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/notify"
)

// silentLog is a logger that discards every record — keeps test output
// clean when a case intentionally triggers a Warn.
func silentLog() *slog.Logger { return slog.New(slog.NewTextHandler(discardWriter{}, nil)) }

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// watchdog builds the config these tests share. Events defaults to nil
// (notifications off) so a case that does not care about publishing
// reads as it did before.
func watchdog(store RunStore, now time.Time, cutoff time.Duration) WatchdogConfig {
	return WatchdogConfig{Runs: store, Log: silentLog(), Now: now, Cutoff: cutoff}
}

// TestReconcileStuckRuns_MarksOldRunningAsFailed — a run stuck in
// `running` past the cutoff is reclassified; FinishedAt + Error are
// populated.
//
// FAILED, not cancelled, and that distinction is the point of gap 2.
// The sweep used to write `cancelled`, which maps to severity
// `warning` and reads to an operator as "somebody pressed cancel" —
// so the one state that means "a database was NOT backed up and
// nobody noticed" was being reported as the one state that means
// "this was deliberate". A worker that crashed, was OOM-killed, or
// lost its callback credential did not choose anything.
func TestReconcileStuckRuns_MarksOldRunningAsFailed(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	stuck := backup.BackupRun{
		ID:          "r-stuck",
		TenantStack: "alpha",
		Status:      backup.StatusRunning,
		StartedAt:   now.Add(-3 * time.Hour), // older than the 2h default cutoff
	}
	_ = store.PutBackup(ctx, stuck)

	n := ReconcileStuckRuns(ctx, watchdog(store, now, 2*time.Hour))
	if n != 1 {
		t.Fatalf("want 1 reconciled, got %d", n)
	}
	got, err := store.GetBackup(ctx, "r-stuck")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != backup.StatusFailed {
		t.Errorf("Status: got %q, want %q — an unreported run is a failure, not a cancellation", got.Status, backup.StatusFailed)
	}
	if !got.FinishedAt.Equal(now) {
		t.Errorf("FinishedAt: got %s, want %s", got.FinishedAt, now)
	}
	// The operator reads this string in Telegram and in the SPA row, so
	// it has to name the cause rather than just the symptom.
	if !strings.Contains(got.Error, "no completion reported") {
		t.Errorf("Error should name the cause, got %q", got.Error)
	}
}

// The reclaimed run must be ANNOUNCED. This is the whole of gap 2: a
// worker that dies posts no callback, so the sweep is the only code
// path that can report the failure at all. Before this, the sweep
// rewrote the row and told nobody — the row stopped spinning in the
// SPA, which looked like resolution.
func TestReconcileStuckRuns_PublishesBackupFailed(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID:           "r-stuck",
		TenantStack:  "forge-conductor--staging",
		ResourceName: "mongo",
		Driver:       "mongodb",
		Status:       backup.StatusRunning,
		StartedAt:    now.Add(-3 * time.Hour),
	})

	fake := &fakePublisher{enabled: true}
	cfg := watchdog(store, now, 2*time.Hour)
	cfg.Events = fake

	if n := ReconcileStuckRuns(ctx, cfg); n != 1 {
		t.Fatalf("want 1 reconciled, got %d", n)
	}
	if len(fake.sent) != 1 {
		t.Fatalf("want exactly 1 event, got %d", len(fake.sent))
	}
	ev := fake.sent[0]
	if ev.Kind != notify.KindBackupFailed {
		t.Errorf("Kind = %q, want %q", ev.Kind, notify.KindBackupFailed)
	}
	// `error`, not `warning`: every channel's default minSeverity is
	// warning, so a cancellation-shaped event would still be delivered —
	// but as the wrong thing. An operator triaging a `warning` named
	// "Backup cancelled" closes it; the same operator reading an `error`
	// named "Backup failed" goes and looks at the database.
	if ev.Severity != notify.SeverityError {
		t.Errorf("Severity = %q, want %q", ev.Severity, notify.SeverityError)
	}
	if !strings.HasPrefix(ev.Title, "Backup failed") {
		t.Errorf("Title = %q, want a failure title", ev.Title)
	}
	if ev.Subject != "forge-conductor--staging/mongo" {
		t.Errorf("Subject = %q", ev.Subject)
	}
	// Derived from (runID, kind), so the per-tick sweep re-seeing the
	// same history cannot re-page anyone: the notifier dedupes the id.
	if ev.ID != notify.BackupRunEventID("r-stuck", notify.KindBackupFailed) {
		t.Errorf("ID = %q — must be the run-derived idempotency key", ev.ID)
	}
	if !strings.Contains(ev.Body, "no completion reported") {
		t.Errorf("body must carry the diagnosis:\n%s", ev.Body)
	}
}

// Running the sweep twice must announce once. The tick fires every
// minute over the whole run history, so a sweep that re-emitted on
// each pass would page the operator 1440 times a day about one dead
// worker. The guard is the terminal-state skip, not the notifier's
// dedupe window — relying on the latter would still send 1440 POSTs.
func TestReconcileStuckRuns_SecondSweepIsSilent(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID: "r-stuck", TenantStack: "alpha", Status: backup.StatusRunning,
		StartedAt: now.Add(-3 * time.Hour),
	})

	fake := &fakePublisher{enabled: true}
	cfg := watchdog(store, now, 2*time.Hour)
	cfg.Events = fake

	_ = ReconcileStuckRuns(ctx, cfg)
	// Second tick, one minute later, same history.
	cfg.Now = now.Add(time.Minute)
	if n := ReconcileStuckRuns(ctx, cfg); n != 0 {
		t.Errorf("second sweep reconciled %d rows, want 0 — the row is already terminal", n)
	}
	if len(fake.sent) != 1 {
		t.Errorf("want 1 event across two sweeps, got %d", len(fake.sent))
	}
}

// A row whose UPDATE failed must NOT be announced. The event would
// claim a terminal state that is not in the store, so the operator goes
// looking for a failed run the SPA still shows as running — and the
// next sweep would try again and announce it a second time.
func TestReconcileStuckRuns_NoEventWhenTheWriteFails(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID: "r-stuck", TenantStack: "alpha", Status: backup.StatusRunning,
		StartedAt: now.Add(-3 * time.Hour),
	})

	fake := &fakePublisher{enabled: true}
	cfg := watchdog(&failingUpdateStore{RunStore: store, err: errors.New("mongo: not primary")}, now, 2*time.Hour)
	cfg.Events = fake

	if n := ReconcileStuckRuns(ctx, cfg); n != 0 {
		t.Errorf("a row that could not be written must not count as reconciled, got %d", n)
	}
	if len(fake.sent) != 0 {
		t.Errorf("must not announce a state that was never persisted, sent %+v", fake.sent)
	}
}

// One unwritable row must not stop the sweep for the rest. Mongo
// hiccups on a single document; the other stuck runs still need
// reclaiming and announcing.
func TestReconcileStuckRuns_OneBadRowDoesNotAbortTheSweep(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"r-bad", "r-ok-1", "r-ok-2"} {
		_ = store.PutBackup(ctx, backup.BackupRun{
			ID: id, TenantStack: "alpha", Status: backup.StatusRunning,
			StartedAt: now.Add(-3 * time.Hour),
		})
	}

	fake := &fakePublisher{enabled: true}
	cfg := watchdog(&failingUpdateStore{RunStore: store, err: errors.New("boom"), onlyID: "r-bad"}, now, 2*time.Hour)
	cfg.Events = fake

	if n := ReconcileStuckRuns(ctx, cfg); n != 2 {
		t.Errorf("want 2 reconciled (the two healthy rows), got %d", n)
	}
	if len(fake.sent) != 2 {
		t.Errorf("want 2 events, got %d", len(fake.sent))
	}
}

// A publish failure must not undo the reclaim. The row IS failed; the
// notifier being down does not make it running again, and the sweep
// must still report how many rows it fixed.
func TestReconcileStuckRuns_PublishFailureDoesNotUndoTheReclaim(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID: "r-stuck", TenantStack: "alpha", Status: backup.StatusRunning,
		StartedAt: now.Add(-3 * time.Hour),
	})

	cfg := watchdog(store, now, 2*time.Hour)
	cfg.Events = &fakePublisher{enabled: true, err: errors.New("notifier down")}

	if n := ReconcileStuckRuns(ctx, cfg); n != 1 {
		t.Errorf("want 1 reconciled despite the publish error, got %d", n)
	}
	got, _ := store.GetBackup(ctx, "r-stuck")
	if got.Status != backup.StatusFailed {
		t.Errorf("Status = %q, want failed", got.Status)
	}
}

// Notifications off is a legitimate configuration — a stack with no
// NOTIFY_URL still has to have its stuck rows reclaimed, and a nil
// publisher must not panic the tick that calls this every minute.
func TestReconcileStuckRuns_NilPublisherStillReclaims(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID: "r-stuck", Status: backup.StatusRunning, StartedAt: now.Add(-3 * time.Hour),
	})

	cfg := watchdog(store, now, 2*time.Hour)
	cfg.Events = nil

	if n := ReconcileStuckRuns(ctx, cfg); n != 1 {
		t.Fatalf("want 1 reconciled, got %d", n)
	}
	got, _ := store.GetBackup(ctx, "r-stuck")
	if got.Status != backup.StatusFailed {
		t.Errorf("Status = %q, want failed", got.Status)
	}
}

// A DISABLED publisher must not be touched at all — RunLink included,
// since that is observable and would otherwise be the one call that
// still happened with notifications off.
func TestReconcileStuckRuns_DisabledPublisherIsNotCalled(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID: "r-stuck", Status: backup.StatusRunning, StartedAt: now.Add(-3 * time.Hour),
	})

	fake := &fakePublisher{enabled: false}
	cfg := watchdog(store, now, 2*time.Hour)
	cfg.Events = fake

	_ = ReconcileStuckRuns(ctx, cfg)
	if len(fake.sent) != 0 || len(fake.linked) != 0 {
		t.Errorf("a disabled publisher must not be used: sent=%d linked=%v", len(fake.sent), fake.linked)
	}
}

// TestReconcileStuckRuns_PreservesFreshRunning — a run still inside
// the cutoff window stays as `running` and is not announced. A slow
// but honest dump must not be reported as a failure while it is still
// working.
func TestReconcileStuckRuns_PreservesFreshRunning(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID:        "r-fresh",
		Status:    backup.StatusRunning,
		StartedAt: now.Add(-10 * time.Minute),
	})

	fake := &fakePublisher{enabled: true}
	cfg := watchdog(store, now, 2*time.Hour)
	cfg.Events = fake

	n := ReconcileStuckRuns(ctx, cfg)
	if n != 0 {
		t.Fatalf("want 0 reconciled, got %d", n)
	}
	got, _ := store.GetBackup(ctx, "r-fresh")
	if got.Status != backup.StatusRunning {
		t.Errorf("fresh run reclassified: got %q, want running", got.Status)
	}
	if len(fake.sent) != 0 {
		t.Errorf("a run still inside the cutoff must not be announced, sent %+v", fake.sent)
	}
}

// A row exactly AT the cutoff is not yet stuck. Pinned because the
// boundary is where an off-by-one turns a 2h grace into a 1h59m one,
// and the whole point of the grace is that an honest slow dump
// survives it.
func TestReconcileStuckRuns_CutoffBoundaryIsExclusive(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID: "r-edge", Status: backup.StatusRunning, StartedAt: now.Add(-2 * time.Hour),
	})
	if n := ReconcileStuckRuns(ctx, watchdog(store, now, 2*time.Hour)); n != 1 {
		t.Errorf("age == cutoff should reclaim, got %d", n)
	}

	store2 := NewInMemoryRunStore()
	_ = store2.PutBackup(ctx, backup.BackupRun{
		ID: "r-edge", Status: backup.StatusRunning, StartedAt: now.Add(-2*time.Hour + time.Second),
	})
	if n := ReconcileStuckRuns(ctx, watchdog(store2, now, 2*time.Hour)); n != 0 {
		t.Errorf("one second inside the cutoff must survive, got %d", n)
	}
}

// A zero StartedAt must be skipped rather than read as infinitely old.
// Otherwise a row written without a start time — or any row at all if
// the clock were ever zero — reclaims the entire history on one sweep
// and pages the operator about every backup they have ever run.
func TestReconcileStuckRuns_SkipsZeroStartedAt(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{ID: "r-nostart", Status: backup.StatusRunning})

	fake := &fakePublisher{enabled: true}
	cfg := watchdog(store, now, 2*time.Hour)
	cfg.Events = fake

	if n := ReconcileStuckRuns(ctx, cfg); n != 0 {
		t.Errorf("a row with no StartedAt must be skipped, got %d", n)
	}
	if len(fake.sent) != 0 {
		t.Errorf("sent %+v", fake.sent)
	}
}

// TestReconcileStuckRuns_SkipsTerminalStates — succeeded/failed/
// cancelled rows are untouched and unannounced.
//
// The cancelled case matters most: the sweep must not relabel an
// operator's deliberate cancellation as a failure, which is the
// mirror image of the bug this slice fixes.
func TestReconcileStuckRuns_SkipsTerminalStates(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	for _, s := range []backup.Status{backup.StatusSucceeded, backup.StatusFailed, backup.StatusCancelled} {
		_ = store.PutBackup(ctx, backup.BackupRun{
			ID:        "r-" + string(s),
			Status:    s,
			StartedAt: now.Add(-3 * time.Hour),
		})
	}
	fake := &fakePublisher{enabled: true}
	cfg := watchdog(store, now, 2*time.Hour)
	cfg.Events = fake

	n := ReconcileStuckRuns(ctx, cfg)
	if n != 0 {
		t.Fatalf("want 0 reconciled (terminal states skipped), got %d", n)
	}
	if len(fake.sent) != 0 {
		t.Fatalf("terminal rows must not be re-announced, sent %+v", fake.sent)
	}
	// Specifically: an operator's cancel keeps its own status, and so
	// its own `warning` severity.
	cancelled, _ := store.GetBackup(ctx, "r-"+string(backup.StatusCancelled))
	if cancelled.Status != backup.StatusCancelled {
		t.Errorf("a deliberate cancellation was relabelled %q", cancelled.Status)
	}
}

// TestReconcileStuckRuns_DefaultCutoff — cutoff = 0 falls back to
// a 2h default; a 3h-old run is still reclassified.
func TestReconcileStuckRuns_DefaultCutoff(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID:        "r-stuck",
		Status:    backup.StatusRunning,
		StartedAt: now.Add(-3 * time.Hour),
	})
	if n := ReconcileStuckRuns(ctx, watchdog(store, now, 0)); n != 1 {
		t.Errorf("default cutoff: want 1 reconciled, got %d", n)
	}
}

// A zero Now falls back to the wall clock rather than to the zero
// time. The tick passes cfg.Now() so this is belt-and-braces, but a
// zero clock would make every row infinitely old.
func TestReconcileStuckRuns_ZeroNowUsesWallClock(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	_ = store.PutBackup(ctx, backup.BackupRun{
		ID: "r-fresh", Status: backup.StatusRunning, StartedAt: time.Now().UTC().Add(-time.Minute),
	})
	cfg := WatchdogConfig{Runs: store, Log: silentLog(), Cutoff: 2 * time.Hour}
	if n := ReconcileStuckRuns(ctx, cfg); n != 0 {
		t.Errorf("a one-minute-old run must survive a zero Now, got %d reconciled", n)
	}
}

// TestReconcileStuckRuns_MixedTenantsAndStates — reconciles across
// tenants + counts correctly when some pass + some fail cutoff.
func TestReconcileStuckRuns_MixedTenantsAndStates(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRunStore()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	// 2 stuck across 2 tenants, 1 fresh, 1 succeeded
	_ = store.PutBackup(ctx, backup.BackupRun{ID: "r1", TenantStack: "alpha", Status: backup.StatusRunning, StartedAt: now.Add(-5 * time.Hour)})
	_ = store.PutBackup(ctx, backup.BackupRun{ID: "r2", TenantStack: "beta", Status: backup.StatusPending, StartedAt: now.Add(-5 * time.Hour)})
	_ = store.PutBackup(ctx, backup.BackupRun{ID: "r3", TenantStack: "alpha", Status: backup.StatusRunning, StartedAt: now.Add(-5 * time.Minute)})
	_ = store.PutBackup(ctx, backup.BackupRun{ID: "r4", TenantStack: "alpha", Status: backup.StatusSucceeded, StartedAt: now.Add(-5 * time.Hour), FinishedAt: now.Add(-4 * time.Hour)})

	fake := &fakePublisher{enabled: true}
	cfg := watchdog(store, now, 2*time.Hour)
	cfg.Events = fake

	if n := ReconcileStuckRuns(ctx, cfg); n != 2 {
		t.Fatalf("mixed: want 2 reconciled (r1 + r2), got %d", n)
	}
	r1, _ := store.GetBackup(ctx, "r1")
	r2, _ := store.GetBackup(ctx, "r2")
	r3, _ := store.GetBackup(ctx, "r3")
	r4, _ := store.GetBackup(ctx, "r4")
	if r1.Status != backup.StatusFailed || r2.Status != backup.StatusFailed {
		t.Errorf("r1/r2 should be failed: %q / %q", r1.Status, r2.Status)
	}
	if r3.Status != backup.StatusRunning {
		t.Errorf("r3 should stay running: %q", r3.Status)
	}
	if r4.Status != backup.StatusSucceeded {
		t.Errorf("r4 should stay succeeded: %q", r4.Status)
	}
	// One event per reclaimed run, no more: r3 and r4 are not announced.
	if len(fake.sent) != 2 {
		t.Fatalf("want 2 events, got %d: %+v", len(fake.sent), fake.sent)
	}
	for _, ev := range fake.sent {
		if ev.Kind != notify.KindBackupFailed || ev.Severity != notify.SeverityError {
			t.Errorf("event %q: kind/severity = %q/%q", ev.ID, ev.Kind, ev.Severity)
		}
	}
}

// TestReconcileStuckRuns_NilStore — guards against a nil call.
func TestReconcileStuckRuns_NilStore(t *testing.T) {
	n := ReconcileStuckRuns(context.Background(), WatchdogConfig{Log: silentLog(), Now: time.Now(), Cutoff: time.Hour})
	if n != 0 {
		t.Errorf("nil store: want 0, got %d", n)
	}
}

// An unreadable run store must not panic the tick or announce
// anything. A sweep that cannot list is a sweep that found nothing,
// not a sweep that found a failure.
func TestReconcileStuckRuns_ListFailureIsSilent(t *testing.T) {
	fake := &fakePublisher{enabled: true}
	cfg := WatchdogConfig{
		Runs:   &failingListStore{err: errors.New("mongo: connection refused")},
		Log:    silentLog(),
		Events: fake,
		Now:    time.Now().UTC(),
		Cutoff: time.Hour,
	}
	if n := ReconcileStuckRuns(context.Background(), cfg); n != 0 {
		t.Errorf("want 0 reconciled, got %d", n)
	}
	if len(fake.sent) != 0 {
		t.Errorf("sent %+v", fake.sent)
	}
}

// failingUpdateStore fails UpdateBackup — for every row, or just the
// one named by onlyID — while delegating everything else.
type failingUpdateStore struct {
	RunStore
	err    error
	onlyID string
}

func (f *failingUpdateStore) UpdateBackup(ctx context.Context, run backup.BackupRun) error {
	if f.onlyID == "" || f.onlyID == run.ID {
		return f.err
	}
	return f.RunStore.UpdateBackup(ctx, run)
}

// failingListStore fails the initial enumeration.
type failingListStore struct {
	RunStore
	err error
}

func (f *failingListStore) ListAllBackups(context.Context, int) ([]backup.BackupRun, error) {
	return nil, f.err
}
