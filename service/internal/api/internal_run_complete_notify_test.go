// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/notify"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
)

// Gap 1 of the alerting design (docs/design/alerting-and-notifications.md
// §7, "Backup: Fargate callback publishes"): this handler is the ONLY
// place a worker-executed backup reaches a terminal status, and for its
// whole life it wrote the row and told nobody.
//
// That is not a small subset of backups. The Fargate worker is the
// production path for any dump big enough to outlive a Lambda, so every
// failure of every large database was silent — while the feature looked
// fully wired: the publisher existed, NOTIFY_TOKEN was minted, the URL
// resolved, and the one call site using them was scheduler.RunOnce, the
// in-process path an operator is already watching.
//
// These tests pin the wire so it cannot quietly come loose again.

// capturingPublisher records what the handler published. Mutex-guarded
// because the handler publishes after writeJSON, and a test that reads
// the slice while net/http is still unwinding would otherwise race
// under -race.
type capturingPublisher struct {
	mu      sync.Mutex
	enabled bool
	err     error
	sent    []notify.Event
	linked  []string
}

func (c *capturingPublisher) Publish(_ context.Context, ev notify.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, ev)
	return c.err
}

func (c *capturingPublisher) Enabled() bool { return c.enabled }

func (c *capturingPublisher) RunLink(path string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.linked = append(c.linked, path)
	return "https://backup.example.com" + path
}

func (c *capturingPublisher) events() []notify.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]notify.Event(nil), c.sent...)
}

func (c *capturingPublisher) links() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.linked...)
}

func workerClaims(id string) *Claims {
	return &Claims{Op: OpWorker, RegisteredClaims: jwt.RegisteredClaims{Subject: "worker:" + id}}
}

// The headline case: a worker reporting failure must page somebody.
func TestInternalRunComplete_FailedPublishesBackupFailed(t *testing.T) {
	store := seedRun(t, "r1")
	pub := &capturingPublisher{enabled: true}

	rr := doCompleteWith(t,
		InternalRunCompleteConfig{Runs: store, Events: pub, Log: silentAPILog()},
		"r1", `{"status":"failed","error":"mongodump: connection reset by peer"}`,
		workerClaims("r1"))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d; body=%q", rr.Code, rr.Body.String())
	}

	sent := pub.events()
	if len(sent) != 1 {
		t.Fatalf("want exactly 1 event, got %d: %+v", len(sent), sent)
	}
	ev := sent[0]
	if ev.Kind != notify.KindBackupFailed {
		t.Errorf("Kind = %q, want %q", ev.Kind, notify.KindBackupFailed)
	}
	// `error`, above every channel's default minSeverity of `warning`.
	// Mapped one notch lower this event would be built, published,
	// accepted by the notifier, and then dropped before delivery — the
	// exact shape of the forge-notifier bug where every `info`
	// notification vanished for months.
	if ev.Severity != notify.SeverityError {
		t.Errorf("Severity = %q, want %q", ev.Severity, notify.SeverityError)
	}
	if !strings.HasPrefix(ev.Title, "Backup failed") {
		t.Errorf("Title = %q", ev.Title)
	}
	if ev.Subject != "alpha/db1" {
		t.Errorf("Subject = %q, want tenant/resource", ev.Subject)
	}
	if ev.ID != notify.BackupRunEventID("r1", notify.KindBackupFailed) {
		t.Errorf("ID = %q — must be the run-derived idempotency key", ev.ID)
	}
	// The worker's own error text, which is the only diagnosis an
	// operator reading the Telegram message has.
	if !strings.Contains(ev.Body, "connection reset by peer") {
		t.Errorf("body must carry the worker's error:\n%s", ev.Body)
	}
	if ev.URL != "https://backup.example.com/#/runs/r1" {
		t.Errorf("URL = %q — the operator taps this from the message", ev.URL)
	}
	if ev.Labels["runId"] != "r1" || ev.Labels["tenant"] != "alpha" {
		t.Errorf("Labels = %v", ev.Labels)
	}
	// The event must describe the state that was PERSISTED, not the
	// state the request asked for.
	row, _ := store.GetBackup(context.Background(), "r1")
	if row.Status != backup.StatusFailed {
		t.Errorf("row status = %q, want failed", row.Status)
	}
	if !ev.At.Equal(row.FinishedAt) {
		t.Errorf("At = %v, want the row's FinishedAt %v", ev.At, row.FinishedAt)
	}
}

// Success publishes too, at info. Not for paging — every channel's
// default minimum drops it — but so an operator who explicitly wants a
// green heartbeat can lower one channel's minimum and get one. The
// severity is what keeps that from paging everybody else.
func TestInternalRunComplete_OkPublishesSucceededAtInfo(t *testing.T) {
	store := seedRun(t, "r1")
	pub := &capturingPublisher{enabled: true}

	rr := doCompleteWith(t,
		InternalRunCompleteConfig{Runs: store, Events: pub, Log: silentAPILog()},
		"r1", `{"status":"ok","bytes":2048,"s3_path":"alpha/db1/2026-11-18.archive.gz"}`,
		workerClaims("r1"))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}

	sent := pub.events()
	if len(sent) != 1 {
		t.Fatalf("want 1 event, got %d", len(sent))
	}
	if sent[0].Kind != notify.KindBackupSucceeded {
		t.Errorf("Kind = %q, want %q", sent[0].Kind, notify.KindBackupSucceeded)
	}
	if sent[0].Severity != notify.SeverityInfo {
		t.Errorf("Severity = %q, want %q — success must not page", sent[0].Severity, notify.SeverityInfo)
	}
	// The archive key and size the worker reported, so the message is
	// self-sufficient.
	for _, want := range []string{"size: 2048", "archive: alpha/db1/2026-11-18.archive.gz"} {
		if !strings.Contains(sent[0].Body, want) {
			t.Errorf("body missing %q:\n%s", want, sent[0].Body)
		}
	}
}

// A retried callback must not double-page. The worker retries after a
// transient network hiccup — the response it lost had already flipped
// the row — so the second POST hits the already-terminal branch and
// must return before publishing. Without this guard a flaky worker
// network turns one failure into N identical alerts.
func TestInternalRunComplete_RetriedCallbackPublishesOnce(t *testing.T) {
	store := seedRun(t, "r1")
	pub := &capturingPublisher{enabled: true}
	cfg := InternalRunCompleteConfig{Runs: store, Events: pub, Log: silentAPILog()}

	for i := 0; i < 3; i++ {
		rr := doCompleteWith(t, cfg, "r1", `{"status":"failed","error":"boom"}`, workerClaims("r1"))
		if rr.Code != http.StatusOK {
			t.Fatalf("attempt %d: want 200, got %d", i+1, rr.Code)
		}
	}
	if n := len(pub.events()); n != 1 {
		t.Errorf("3 identical callbacks published %d events, want 1", n)
	}
}

// Nothing is announced when nothing was written. A 403/404/400 must
// publish nothing at all: an event about a run that did not change
// state sends the operator looking for a failure that never happened,
// and a forged credential must not be able to page anyone.
func TestInternalRunComplete_RejectedRequestsPublishNothing(t *testing.T) {
	cases := map[string]struct {
		id     string
		body   string
		claims *Claims
		want   int
	}{
		"foreign worker token": {"r1", `{"status":"failed"}`, workerClaims("r2"), http.StatusForbidden},
		"operator token":       {"r1", `{"status":"failed"}`, &Claims{Op: OpOperator}, http.StatusForbidden},
		"no claims":            {"r1", `{"status":"failed"}`, nil, http.StatusForbidden},
		"unknown run":          {"nope", `{"status":"failed"}`, workerClaims("nope"), http.StatusNotFound},
		"bad status":           {"r1", `{"status":"weird"}`, workerClaims("r1"), http.StatusBadRequest},
		"malformed json":       {"r1", `{`, workerClaims("r1"), http.StatusBadRequest},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := seedRun(t, "r1")
			pub := &capturingPublisher{enabled: true}
			rr := doCompleteWith(t,
				InternalRunCompleteConfig{Runs: store, Events: pub, Log: silentAPILog()},
				tc.id, tc.body, tc.claims)
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d", rr.Code, tc.want)
			}
			if sent := pub.events(); len(sent) != 0 {
				t.Errorf("a rejected callback published %+v", sent)
			}
		})
	}
}

// A store write that fails must publish nothing. The 500 tells the
// worker to retry; an event here would claim a terminal state the store
// does not hold, and the retry would then announce it a second time.
func TestInternalRunComplete_UpdateFailurePublishesNothing(t *testing.T) {
	store := seedRun(t, "r1")
	pub := &capturingPublisher{enabled: true}

	rr := doCompleteWith(t,
		InternalRunCompleteConfig{
			Runs:   &updateFailsStore{RunStore: store, err: errors.New("mongo: not primary")},
			Events: pub, Log: silentAPILog(),
		},
		"r1", `{"status":"failed","error":"boom"}`, workerClaims("r1"))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", rr.Code)
	}
	if sent := pub.events(); len(sent) != 0 {
		t.Errorf("published %+v for a row that was never written", sent)
	}
}

// A publish failure must not fail the callback. The backup's outcome is
// already persisted; turning a notifier outage into a 500 would make
// the worker retry a completion it already reported, and on the failure
// path it would obscure the real failure behind a second one.
func TestInternalRunComplete_PublishErrorDoesNotFailTheCallback(t *testing.T) {
	store := seedRun(t, "r1")
	pub := &capturingPublisher{enabled: true, err: errors.New("notifier down")}

	rr := doCompleteWith(t,
		InternalRunCompleteConfig{Runs: store, Events: pub, Log: silentAPILog()},
		"r1", `{"status":"failed","error":"boom"}`, workerClaims("r1"))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200 despite the publish error, got %d", rr.Code)
	}
	row, _ := store.GetBackup(context.Background(), "r1")
	if row.Status != backup.StatusFailed {
		t.Errorf("row status = %q, want failed", row.Status)
	}
	if n := len(pub.events()); n != 1 {
		t.Errorf("the attempt must still have been made, sent %d", n)
	}
}

// Notifications off is legitimate — a component with no NOTIFY_URL
// still backs up. Neither a nil nor a disabled publisher may panic the
// callback or be touched at all (RunLink included, since that is the
// one call that would otherwise still happen).
func TestInternalRunComplete_PublisherOffIsHarmless(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		store := seedRun(t, "r1")
		rr := doCompleteWith(t,
			InternalRunCompleteConfig{Runs: store, Events: nil, Log: silentAPILog()},
			"r1", `{"status":"failed","error":"boom"}`, workerClaims("r1"))
		if rr.Code != http.StatusOK {
			t.Fatalf("want 200, got %d", rr.Code)
		}
		row, _ := store.GetBackup(context.Background(), "r1")
		if row.Status != backup.StatusFailed {
			t.Errorf("row status = %q, want failed", row.Status)
		}
	})
	t.Run("disabled", func(t *testing.T) {
		store := seedRun(t, "r1")
		pub := &capturingPublisher{enabled: false}
		rr := doCompleteWith(t,
			InternalRunCompleteConfig{Runs: store, Events: pub, Log: silentAPILog()},
			"r1", `{"status":"failed","error":"boom"}`, workerClaims("r1"))
		if rr.Code != http.StatusOK {
			t.Fatalf("want 200, got %d", rr.Code)
		}
		if len(pub.events()) != 0 || len(pub.links()) != 0 {
			t.Errorf("a disabled publisher must not be used: sent=%d linked=%v", len(pub.events()), pub.links())
		}
	})
	// A nil Log with a live publisher must not panic either — the
	// publish helper falls back to slog.Default().
	t.Run("nil log", func(t *testing.T) {
		store := seedRun(t, "r1")
		pub := &capturingPublisher{enabled: true, err: errors.New("notifier down")}
		rr := doCompleteWith(t,
			InternalRunCompleteConfig{Runs: store, Events: pub},
			"r1", `{"status":"failed","error":"boom"}`, workerClaims("r1"))
		if rr.Code != http.StatusOK {
			t.Fatalf("want 200, got %d", rr.Code)
		}
	})
}

// The publish must survive the request context being cancelled, which
// is what net/http does to it once the response is written. The handler
// uses context.WithoutCancel for exactly this; without it the publish
// would fail on a context the handler itself just invalidated — and
// would do so only in production, where the client actually goes away.
func TestInternalRunComplete_PublishesAfterRequestContextCancelled(t *testing.T) {
	store := seedRun(t, "r1")
	pub := &ctxCapturingPublisher{capturingPublisher: capturingPublisher{enabled: true}}

	rr := doCompleteWith(t,
		InternalRunCompleteConfig{Runs: store, Events: pub, Log: silentAPILog()},
		"r1", `{"status":"failed","error":"boom"}`, workerClaims("r1"))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	if len(pub.events()) != 1 {
		t.Fatalf("want 1 event, got %d", len(pub.events()))
	}
	if err := pub.ctxErr; err != nil {
		t.Errorf("publish context was already done (%v) — WithoutCancel is not being applied", err)
	}
	// And it must still be bounded, so a hung notifier cannot keep a
	// Lambda invocation alive until the platform kills it.
	if !pub.hadDeadline {
		t.Error("publish context has no deadline — a hung notifier would stall the invocation")
	}
}

// ctxCapturingPublisher records the state of the context it was handed.
type ctxCapturingPublisher struct {
	capturingPublisher
	ctxErr      error
	hadDeadline bool
}

func (c *ctxCapturingPublisher) Publish(ctx context.Context, ev notify.Event) error {
	c.ctxErr = ctx.Err()
	_, c.hadDeadline = ctx.Deadline()
	return c.capturingPublisher.Publish(ctx, ev)
}

// silentAPILog discards every record — several cases here intentionally
// trigger a publish-failure log line.
func silentAPILog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// updateFailsStore makes UpdateBackup fail while delegating the rest.
type updateFailsStore struct {
	scheduler.RunStore
	err error
}

func (u *updateFailsStore) UpdateBackup(context.Context, backup.BackupRun) error { return u.err }
