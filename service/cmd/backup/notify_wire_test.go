// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/notify"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/retention"
)

// These three tests exist because every OTHER test of the two publish
// paths builds its own config.
//
// internal_run_complete_notify_test.go constructs an
// InternalRunCompleteConfig with a fake publisher in it, and
// scheduler_tick_watchdog_test.go constructs a SchedulerTickConfig the
// same way. Both pass with main.go never setting `Events` at all —
// which is precisely the state this slice found the service in: the
// publisher existed, the token was minted, the URL resolved, and the
// Fargate callback was wired to none of it. "Present, correct, and read
// by nothing" is the bug shape, and only a test that boots the real
// binary and watches the real socket can see it.
//
// Same reasoning (and same idiom) as version_wire_test.go and
// operator_key_wire_test.go; the helpers okBuild/okStart/okMint/okDo
// are shared from the latter.

const (
	// Deliberately not a credential-shaped string: the notifier is a
	// stub in this process and verifies nothing. It is asserted on
	// arrival only to prove NOTIFY_TOKEN reaches the Authorization
	// header, which is the other half of the same wire.
	nwNotifyToken = "notify-wiretest-token"
	nwSelfURL     = "https://backup.wiretest.invalid"
	nwTenant      = "app--staging"
)

// nwNotifier stands in for sc-component-notifier's ingest route.
type nwNotifier struct {
	mu     sync.Mutex
	events []notify.Event
	auths  []string
	paths  []string
}

func nwStartNotifier(t *testing.T) (*nwNotifier, string) {
	t.Helper()
	n := &nwNotifier{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev notify.Event
		_ = json.NewDecoder(r.Body).Decode(&ev)
		n.mu.Lock()
		n.events = append(n.events, ev)
		n.auths = append(n.auths, r.Header.Get("Authorization"))
		n.paths = append(n.paths, r.URL.Path)
		n.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)
	return n, srv.URL
}

func (n *nwNotifier) snapshot() ([]notify.Event, []string, []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]notify.Event(nil), n.events...),
		append([]string(nil), n.auths...),
		append([]string(nil), n.paths...)
}

// await polls until `want` events have arrived, or fails. The publish
// on the callback path happens AFTER the response is written (so the
// worker does not wait out a publish timeout for a callback it has
// already made), so the POST returning is not evidence the event was
// sent yet.
func (n *nwNotifier) await(t *testing.T, want int, logs *okLogs) []notify.Event {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		evs, _, _ := n.snapshot()
		if len(evs) >= want {
			return evs
		}
		if time.Now().After(deadline) {
			t.Fatalf("notifier received %d events, want %d, within 30s\nservice logs:\n%s",
				len(evs), want, logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// nwEnv is the notify wiring every test here boots with. `root` is
// passed as a second STORAGE_PATH: exec dedupes a repeated key to the
// LAST occurrence, so this overrides okStart's own t.TempDir() and
// gives the test a path it can seed rows into.
func nwEnv(notifierURL, root string) []string {
	return []string{
		"NOTIFY_URL=" + notifierURL,
		"NOTIFY_TOKEN=" + nwNotifyToken,
		"BACKUP_AGENT_URL=" + nwSelfURL,
		"STORAGE_PATH=" + root,
	}
}

// nwSeedRun writes one run row straight into the colocated meta store's
// key layout, which is how a test gets a `running` row in front of a
// binary that owns its own store.
//
// This duplicates meta.backupRunKey (unexported, other package) on
// purpose rather than widening that API for a test. If the layout
// moves, the seeded row becomes invisible to the service — so every
// caller below asserts a premise that fails loudly on exactly that,
// instead of passing vacuously with nothing to sweep.
func nwSeedRun(t *testing.T, root string, run backup.BackupRun) {
	t.Helper()
	key := "_meta/runs/" + retention.Enc(run.TenantStack) + "/" +
		retention.FormatTS(run.StartedAt) + "-" + retention.Enc(run.ID) + ".json"
	path := filepath.Join(root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func nwRunningRun(id string, startedAt time.Time) backup.BackupRun {
	return backup.BackupRun{
		ID:            id,
		TenantStack:   nwTenant,
		ResourceName:  "mongo",
		Driver:        "mongodb",
		Status:        backup.StatusRunning,
		StartedAt:     startedAt,
		TriggerSource: "schedule",
	}
}

// nwFindEvent returns the first event of `kind`, or fails naming what
// did arrive.
func nwFindEvent(t *testing.T, evs []notify.Event, kind string) notify.Event {
	t.Helper()
	for _, ev := range evs {
		if ev.Kind == kind {
			return ev
		}
	}
	kinds := make([]string, 0, len(evs))
	for _, ev := range evs {
		kinds = append(kinds, ev.Kind+"/"+ev.Severity)
	}
	t.Fatalf("no %q event; got %v", kind, kinds)
	return notify.Event{}
}

// TestBinaryPublishesWorkerCallbackFailureToTheNotifier — gap 1, live.
//
// The Fargate worker POSTs its own failure to
// /api/v1/internal/runs/{id}/complete. Until this slice the binary
// flipped the row to `failed` there and told nobody, so alerting was
// silent for exactly the dumps big enough to need a worker. This boots
// the real binary against a real socket and asserts the event lands.
func TestBinaryPublishesWorkerCallbackFailureToTheNotifier(t *testing.T) {
	notifier, notifierURL := nwStartNotifier(t)
	root := t.TempDir()
	base, logs, _ := okStart(t, okBuild(t), nwEnv(notifierURL, root)...)
	if base == "" {
		t.Fatalf("binary exited at boot\nlogs:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "notifications on") {
		t.Fatalf("binary did not report notifications on — NOTIFY_URL was not read\nlogs:\n%s", logs.String())
	}

	// Seeded AFTER boot so the startup sweep cannot be what reports it;
	// and only a minute old, so the watchdog would skip it anyway.
	const runID = "nw-callback-1"
	nwSeedRun(t, root, nwRunningRun(runID, time.Now().UTC().Add(-time.Minute)))

	got := okDo(t, "POST", base+"/api/v1/internal/runs/"+runID+"/complete",
		"Authorization", okMint(t, okTenantKey, "worker", nwTenant, "worker:"+runID),
		map[string]any{"status": "failed", "error": "mongodump: signal: killed"})
	// Premise: a 404 here means the seeded row was never visible to the
	// service (key layout moved), so a missing event would prove nothing.
	if got == http.StatusNotFound {
		t.Fatalf("callback = 404: the seeded run row is not visible to the service — the colocated key layout moved and nwSeedRun needs updating")
	}
	if got != http.StatusOK {
		t.Fatalf("callback = %d, want 200\nlogs:\n%s", got, logs.String())
	}

	evs := notifier.await(t, 1, logs)
	ev := nwFindEvent(t, evs, notify.KindBackupFailed)

	if ev.Severity != notify.SeverityError {
		t.Errorf("Severity = %q, want %q — warning is every channel's default minimum, so anything lower is a notification nobody receives",
			ev.Severity, notify.SeverityError)
	}
	if ev.ID != notify.BackupRunEventID(runID, notify.KindBackupFailed) {
		t.Errorf("ID = %q, want the run-derived idempotency key", ev.ID)
	}
	if ev.Subject != nwTenant+"/mongo" {
		t.Errorf("Subject = %q", ev.Subject)
	}
	if !strings.Contains(ev.Body, "signal: killed") {
		t.Errorf("body does not carry the worker's error:\n%s", ev.Body)
	}
	// BACKUP_AGENT_URL → the deep link the operator taps from Telegram.
	if ev.URL != nwSelfURL+"/#/runs/"+runID {
		t.Errorf("URL = %q, want %q", ev.URL, nwSelfURL+"/#/runs/"+runID)
	}

	_, auths, paths := notifier.snapshot()
	if paths[0] != "/api/v1/events" {
		t.Errorf("POSTed to %q, want /api/v1/events", paths[0])
	}
	if auths[0] != "Bearer "+nwNotifyToken {
		t.Errorf("Authorization = %q — NOTIFY_TOKEN did not reach the request", auths[0])
	}
}

// TestBinaryPublishesWatchdogSweepFromTheSchedulerTick — gap 2, live.
//
// A worker that crashed, was OOM-killed, or lost its callback
// credential posts nothing, so the tick's sweep is the ONLY thing that
// can report it. The row is seeded after boot precisely so the startup
// sweep cannot be the one that announces it: this test must fail when
// the tick's Events wire is removed, and pass only because the tick
// swept.
func TestBinaryPublishesWatchdogSweepFromTheSchedulerTick(t *testing.T) {
	notifier, notifierURL := nwStartNotifier(t)
	root := t.TempDir()
	base, logs, _ := okStart(t, okBuild(t), nwEnv(notifierURL, root)...)
	if base == "" {
		t.Fatalf("binary exited at boot\nlogs:\n%s", logs.String())
	}
	if evs, _, _ := notifier.snapshot(); len(evs) != 0 {
		t.Fatalf("notifier heard %d events before anything was seeded: %+v", len(evs), evs)
	}

	// 3h old against the watchdog's 2h default cutoff.
	const runID = "nw-stuck-1"
	nwSeedRun(t, root, nwRunningRun(runID, time.Now().UTC().Add(-3*time.Hour)))

	if got := okDo(t, "POST", base+"/api/v1/scheduler/tick",
		"X-SC-Authorization", okMint(t, okTenantKey, "scheduler", "", "scheduler"), nil); got/100 != 2 {
		t.Fatalf("scheduler tick = %d, want 2xx\nlogs:\n%s", got, logs.String())
	}

	evs := notifier.await(t, 1, logs)
	ev := nwFindEvent(t, evs, notify.KindBackupFailed)

	// failed, not cancelled: a run that never reported is not a
	// deliberate stop, and `cancelled` maps to a warning operators
	// correctly read as "somebody pressed cancel".
	if ev.Severity != notify.SeverityError {
		t.Errorf("Severity = %q, want %q", ev.Severity, notify.SeverityError)
	}
	if ev.ID != notify.BackupRunEventID(runID, notify.KindBackupFailed) {
		t.Errorf("ID = %q, want the run-derived idempotency key", ev.ID)
	}
	// The message the operator actually reads; "no completion reported"
	// is actionable where "interrupted" is not.
	if !strings.Contains(ev.Body, "no completion reported within") {
		t.Errorf("body does not name the watchdog's diagnosis:\n%s", ev.Body)
	}

	// A second tick must not re-announce: the row is terminal now, so
	// the sweep skips it. (The notifier dedupes the id for 24h too, but
	// that is the notifier's insurance, not this component's excuse.)
	if got := okDo(t, "POST", base+"/api/v1/scheduler/tick",
		"X-SC-Authorization", okMint(t, okTenantKey, "scheduler", "", "scheduler"), nil); got/100 != 2 {
		t.Fatalf("second scheduler tick = %d, want 2xx", got)
	}
	time.Sleep(500 * time.Millisecond)
	if after, _, _ := notifier.snapshot(); len(after) != len(evs) {
		t.Errorf("second tick announced again: %d events, want %d", len(after), len(evs))
	}
}

// TestBinaryPublishesWatchdogSweepAtStartup — the second line of
// defence, live.
//
// The startup sweep is the one that reclaims rows on a stack whose
// EventBridge rule is misconfigured or disabled, so it has its own
// Events wire in main.go and its own way of going quiet. Seeded BEFORE
// boot and asserted with no tick fired at all.
func TestBinaryPublishesWatchdogSweepAtStartup(t *testing.T) {
	notifier, notifierURL := nwStartNotifier(t)
	root := t.TempDir()

	const runID = "nw-startup-stuck-1"
	nwSeedRun(t, root, nwRunningRun(runID, time.Now().UTC().Add(-3*time.Hour)))

	base, logs, _ := okStart(t, okBuild(t), nwEnv(notifierURL, root)...)
	if base == "" {
		t.Fatalf("binary exited at boot\nlogs:\n%s", logs.String())
	}

	evs := notifier.await(t, 1, logs)
	ev := nwFindEvent(t, evs, notify.KindBackupFailed)
	if ev.ID != notify.BackupRunEventID(runID, notify.KindBackupFailed) {
		t.Errorf("ID = %q, want the run-derived idempotency key", ev.ID)
	}
	if ev.Severity != notify.SeverityError {
		t.Errorf("Severity = %q, want %q", ev.Severity, notify.SeverityError)
	}
	if !strings.Contains(logs.String(), "startup watchdog reclassified stuck runs") {
		t.Errorf("no startup-sweep log line\nlogs:\n%s", logs.String())
	}
}
