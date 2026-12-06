// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/notify"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

// The other half of gap 2 (design doc §7.2): the stuck-run sweep has to
// run on EVERY tick, not only at cold start.
//
// It used to live in main.go's startup path alone. On Lambda that is
// nearly never: an idle fleet does not cold-start, so the one sweep
// that would have reclaimed — and announced — a dead worker's run was
// waiting for a container restart that might be days away. Meanwhile
// the row sat in `running`, which also suppresses the tenant's next
// dispatch, so the tenant stopped being backed up at all and the only
// visible symptom was a spinner.
//
// EventBridge hits this route every minute, so this is where the sweep
// belongs. These tests pin that it is actually called from here.

// tickSweepEnv gives the handler a valid Fargate config with an ECS
// client that reports nothing in flight, so the tick gets past dispatch
// config and reaches (or has already done) the sweep.
func tickSweepEnv(t *testing.T) {
	t.Helper()
	restore := setupTickEnv(t)
	t.Cleanup(restore)
}

func stuckRunStore(t *testing.T, now time.Time, age time.Duration) *scheduler.InMemoryRunStore {
	t.Helper()
	runs := scheduler.NewInMemoryRunStore()
	_ = runs.PutBackup(context.Background(), backup.BackupRun{
		ID:           "r-stuck",
		TenantStack:  "alpha",
		ResourceName: "alpha",
		Driver:       "mongodb",
		Status:       backup.StatusRunning,
		StartedAt:    now.Add(-age),
	})
	return runs
}

// noInFlightEcs reports nothing running and accepts any RunTask, so a
// tick reaches dispatch without an AWS call.
func noInFlightEcs() func(context.Context, *FargateDispatchConfig) (EcsClient, error) {
	fake := &fakeEcs{
		runTask: func(context.Context, *ecs.RunTaskInput, ...func(*ecs.Options)) (*ecs.RunTaskOutput, error) {
			return &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:aws:ecs:...:task/t-1")}}}, nil
		},
	}
	return func(context.Context, *FargateDispatchConfig) (EcsClient, error) { return fake, nil }
}

// One tick reclaims a run whose worker never called back, and
// announces it. Nothing else in the system can report this failure:
// the worker is gone, so there is no callback coming.
func TestSchedulerTick_SweepsAndAnnouncesStuckRuns(t *testing.T) {
	tickSweepEnv(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	ten := tenant.NewInMemoryStore()
	runs := stuckRunStore(t, now, 5*time.Hour)
	pub := &capturingPublisher{enabled: true}

	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Events: pub,
		Now:        func() time.Time { return now },
		EcsFactory: noInFlightEcs(),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", rr.Code, rr.Body.String())
	}

	row, _ := runs.GetBackup(context.Background(), "r-stuck")
	if row.Status != backup.StatusFailed {
		t.Errorf("stuck row = %q, want failed — the tick did not sweep", row.Status)
	}
	sent := pub.events()
	if len(sent) != 1 {
		t.Fatalf("want 1 event from the sweep, got %d: %+v", len(sent), sent)
	}
	if sent[0].Kind != notify.KindBackupFailed || sent[0].Severity != notify.SeverityError {
		t.Errorf("kind/severity = %q/%q", sent[0].Kind, sent[0].Severity)
	}
	if !strings.Contains(sent[0].Body, "no completion reported") {
		t.Errorf("body must carry the diagnosis:\n%s", sent[0].Body)
	}
}

// The sweep must run BEFORE the due-check, so the tenant whose worker
// died gets dispatched again on THIS tick.
//
// Ordering is the whole value here: a row in `running` is exactly what
// inFlightRun reads to suppress the next dispatch, so sweeping after
// the due-check would leave the tenant skipped for one more interval
// every time — and at a long interval that is hours of no backups
// after the failure was already detectable.
//
// The ages are chosen so the test can only pass if the order is right.
// The stuck row is 70 minutes old, which is INSIDE the 90-minute
// InFlightWindow: left in `running` it suppresses dispatch, so a sweep
// placed after the due-check gives firedCount 0. The cutoff is pinned
// to 60 minutes so the sweep does reclaim it. With a 5-hour row this
// assertion would hold either way — the row would be past the window
// too — and the test would prove nothing.
func TestSchedulerTick_SweepRunsBeforeTheDueCheck(t *testing.T) {
	tickSweepEnv(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	ten, _ := seedTenantWithDB(t)
	runs := stuckRunStore(t, now, 70*time.Minute)

	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs,
		MintWorker:     MintWorkerJWT([]byte("test-signing-key-at-least-32-byt")),
		AgentURL:       "https://backup.example.com",
		Now:            func() time.Time { return now },
		StuckRunCutoff: 60 * time.Minute,
		EcsFactory:     noInFlightEcs(),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", rr.Code, rr.Body.String())
	}
	// Guard the premise: if the sweep did not reclaim the row, the
	// firedCount assertion below is measuring something else.
	row, _ := runs.GetBackup(context.Background(), "r-stuck")
	if row.Status != backup.StatusFailed {
		t.Fatalf("premise broken: the row was not swept (%q)", row.Status)
	}
	// The tenant is due (its only history is the reclaimed failure, and
	// failures never count as a success), so it fires on this tick.
	if !strings.Contains(rr.Body.String(), `"firedCount":1`) {
		t.Errorf("the swept tenant should have been dispatched on this tick: %s", rr.Body.String())
	}
}

// The negative control for the test above: the SAME 70-minute row, left
// unswept because the cutoff is longer than its age, DOES suppress
// dispatch. Without this the ordering test cannot distinguish "the sweep
// ran first" from "the in-flight check never mattered".
func TestSchedulerTick_UnsweptInFlightRunStillSuppressesDispatch(t *testing.T) {
	tickSweepEnv(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	ten, _ := seedTenantWithDB(t)
	runs := stuckRunStore(t, now, 70*time.Minute)

	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs,
		MintWorker: MintWorkerJWT([]byte("test-signing-key-at-least-32-byt")),
		AgentURL:   "https://backup.example.com",
		Now:        func() time.Time { return now },
		// 2h: the row is NOT yet stuck, so it stays `running`.
		StuckRunCutoff: 2 * time.Hour,
		EcsFactory:     noInFlightEcs(),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), `"firedCount":0`) {
		t.Errorf("an in-flight run must suppress dispatch: %s", rr.Body.String())
	}
}

// A fresh run is not swept by the tick either — the cutoff is the
// watchdog's, and an honest slow dump must survive a tick that happens
// to land in the middle of it. Every minute is a lot of chances to get
// this wrong.
func TestSchedulerTick_DoesNotSweepFreshRuns(t *testing.T) {
	tickSweepEnv(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	ten := tenant.NewInMemoryStore()
	runs := stuckRunStore(t, now, 10*time.Minute)
	pub := &capturingPublisher{enabled: true}

	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Events: pub,
		Now:        func() time.Time { return now },
		EcsFactory: noInFlightEcs(),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d", rr.Code)
	}
	row, _ := runs.GetBackup(context.Background(), "r-stuck")
	if row.Status != backup.StatusRunning {
		t.Errorf("a 10-minute-old run was swept: %q", row.Status)
	}
	if len(pub.events()) != 0 {
		t.Errorf("published %+v for a run still inside the cutoff", pub.events())
	}
}

// Minute after minute, one dead worker must produce ONE alert. The tick
// re-sweeps the entire run history every time it fires, so a sweep that
// re-announced terminal rows would send 1440 alerts a day about a
// single failure — and the dedupe window in the notifier would not save
// the operator from 1440 POSTs.
func TestSchedulerTick_RepeatedTicksAnnounceOnce(t *testing.T) {
	tickSweepEnv(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	ten := tenant.NewInMemoryStore()
	runs := stuckRunStore(t, now, 5*time.Hour)
	pub := &capturingPublisher{enabled: true}

	clock := now
	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Events: pub,
		Now:        func() time.Time { return clock },
		EcsFactory: noInFlightEcs(),
	})
	for i := 0; i < 5; i++ {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
		if rr.Code != http.StatusAccepted {
			t.Fatalf("tick %d: want 202, got %d", i+1, rr.Code)
		}
		clock = clock.Add(time.Minute)
	}
	if n := len(pub.events()); n != 1 {
		t.Errorf("5 ticks published %d events, want 1", n)
	}
}

// StuckRunCutoff is honoured, so an operator can tighten or loosen the
// grace period without editing the watchdog.
func TestSchedulerTick_HonoursStuckRunCutoff(t *testing.T) {
	tickSweepEnv(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	ten := tenant.NewInMemoryStore()
	runs := stuckRunStore(t, now, 20*time.Minute)

	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs,
		Now:            func() time.Time { return now },
		StuckRunCutoff: 15 * time.Minute,
		EcsFactory:     noInFlightEcs(),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d", rr.Code)
	}
	row, _ := runs.GetBackup(context.Background(), "r-stuck")
	if row.Status != backup.StatusFailed {
		t.Errorf("a 20-minute-old run under a 15-minute cutoff = %q, want failed", row.Status)
	}
}

// A forged or under-privileged token must not reach the sweep. It
// rewrites run rows and sends notifications, so it sits behind the same
// scheduler/operator gate as dispatch rather than in front of it.
func TestSchedulerTick_SweepIsBehindTheAuthGate(t *testing.T) {
	tickSweepEnv(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	ten := tenant.NewInMemoryStore()
	runs := stuckRunStore(t, now, 5*time.Hour)
	pub := &capturingPublisher{enabled: true}

	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Events: pub,
		Now:        func() time.Time { return now },
		EcsFactory: noInFlightEcs(),
	})
	req := httptest.NewRequest("POST", "/api/v1/scheduler/tick", nil)
	req = req.WithContext(context.WithValue(req.Context(), claimsKey{}, &Claims{Op: OpRegister, Tenant: "alpha"}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d", rr.Code)
	}
	row, _ := runs.GetBackup(context.Background(), "r-stuck")
	if row.Status != backup.StatusRunning {
		t.Errorf("a register token swept the run store: %q", row.Status)
	}
	if len(pub.events()) != 0 {
		t.Errorf("a register token published %+v", pub.events())
	}
}

// The in-process (Cloud Run / long-lived host) path must be swept too.
// It returns early, before the Fargate branch, so a sweep placed after
// that early return would cover only half the fleet — and the in-process
// path is exactly where a host OOM leaves a row stranded with no worker
// callback to reconcile it.
func TestSchedulerTick_InProcessPathIsAlsoSwept(t *testing.T) {
	for _, k := range []string{"BACKUP_ECS_CLUSTER_NAME", "BACKUP_ECS_TASK_FAMILY", "BACKUP_ECS_SUBNETS"} {
		t.Setenv(k, "")
	}
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	d := &fakeDumper{payload: "x"}
	sch, _, ten, _ := inProcessScheduler(t, d)
	runs := stuckRunStore(t, now, 5*time.Hour)
	pub := &capturingPublisher{enabled: true}

	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Sch: sch, Events: pub,
		Now:        func() time.Time { return now },
		Getenv:     envMap(map[string]string{"K_SERVICE": "backup"}),
		EcsFactory: panickingEcs(t),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", rr.Code, rr.Body.String())
	}
	row, _ := runs.GetBackup(context.Background(), "r-stuck")
	if row.Status != backup.StatusFailed {
		t.Errorf("the in-process tick did not sweep: %q", row.Status)
	}
	if len(pub.events()) != 1 {
		t.Errorf("want 1 event, got %d", len(pub.events()))
	}
}
