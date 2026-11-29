// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ecs"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/driver"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/storage"
	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDispatchModeFromEnv(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want DispatchMode
	}{
		{"lambda with ECS env", map[string]string{"BACKUP_ECS_CLUSTER_NAME": "c"}, DispatchFargate},
		{"long-lived host without ECS", map[string]string{}, DispatchInProcess},
		{"cloud run via K_SERVICE ignores leaked ECS env", map[string]string{"K_SERVICE": "bk", "BACKUP_ECS_CLUSTER_NAME": "c"}, DispatchInProcess},
		{"cloud run via SC_COMPUTE", map[string]string{"SC_COMPUTE": "cloudrun", "BACKUP_ECS_CLUSTER_NAME": "c"}, DispatchInProcess},
		{"other SC_COMPUTE keeps Fargate", map[string]string{"SC_COMPUTE": "lambda", "BACKUP_ECS_CLUSTER_NAME": "c"}, DispatchFargate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DispatchModeFromEnv(envMap(tc.env)); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// fakeDumper writes a fixed payload, or fails.
type fakeDumper struct {
	driver.MongoDBDriver
	payload string
	err     error
	calls   int
}

func (f *fakeDumper) Name() string { return "mongodb" }

func (f *fakeDumper) Dump(_ context.Context, _ driver.ConnectionSpec, out io.Writer) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	_, err := io.WriteString(out, f.payload)
	return err
}

func inProcessScheduler(t *testing.T, d *fakeDumper) (*scheduler.Scheduler, *storage.FSStore, *tenant.InMemoryStore, *scheduler.InMemoryRunStore) {
	t.Helper()
	ten, runs := seedTenantWithDB(t)
	fs, err := storage.NewFSStore(context.Background(), storage.FSConfig{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	sch := scheduler.New(scheduler.Config{}, ten, runs, fs, slog.New(slog.NewTextHandler(io.Discard, nil)),
		func(string) (driver.Driver, error) { return d, nil })
	return sch, fs, ten, runs
}

func panickingEcs(t *testing.T) func(context.Context, *FargateDispatchConfig) (EcsClient, error) {
	return func(context.Context, *FargateDispatchConfig) (EcsClient, error) {
		t.Error("ECS must not be used on Cloud Run")
		return &fakeEcs{runTask: func(context.Context, *ecs.RunTaskInput, ...func(*ecs.Options)) (*ecs.RunTaskOutput, error) {
			return nil, errors.New("unreachable")
		}}, nil
	}
}

// On Cloud Run the tick dumps in-process: the archive lands in the
// store, the run row is succeeded, and ECS is never touched even though
// the AWS ECS env is present.
func TestSchedulerTick_CloudRunDumpsInProcess(t *testing.T) {
	restore := setupTickEnv(t)
	defer restore()
	d := &fakeDumper{payload: "dump-bytes"}
	sch, fs, ten, runs := inProcessScheduler(t, d)

	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Sch: sch, EcsFactory: panickingEcs(t),
		Getenv: envMap(map[string]string{"K_SERVICE": "backup"}),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("got %d: %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Dispatch string `json:"dispatch"`
		Fired    []struct {
			RunID  string `json:"runId"`
			Status string `json:"status"`
		} `json:"fired"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Dispatch != string(DispatchInProcess) || len(body.Fired) != 1 || body.Fired[0].Status != string(backup.StatusSucceeded) {
		t.Fatalf("unexpected tick body: %s", rr.Body.String())
	}
	run, err := runs.GetBackup(context.Background(), body.Fired[0].RunID)
	if err != nil || run.Status != backup.StatusSucceeded || run.S3Path == "" {
		t.Fatalf("run row: %+v err=%v", run, err)
	}
	rc, err := fs.Get(context.Background(), run.S3Path)
	if err != nil {
		t.Fatalf("archive missing: %v", err)
	}
	defer rc.Close()
	if got, _ := io.ReadAll(rc); string(got) != "dump-bytes" {
		t.Fatalf("archive content %q", got)
	}
}

// A failing dump is recorded as failed, not hidden behind a 202 with no
// trace.
func TestSchedulerTick_CloudRunDumpFailureIsRecorded(t *testing.T) {
	d := &fakeDumper{err: errors.New("pg_dump: permission denied")}
	sch, _, ten, runs := inProcessScheduler(t, d)
	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Sch: sch,
		Getenv: envMap(map[string]string{"SC_COMPUTE": "cloudrun"}),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if !strings.Contains(rr.Body.String(), string(backup.StatusFailed)) {
		t.Fatalf("failed dump not reported: %s", rr.Body.String())
	}
	list, _ := runs.ListBackupsByTenant(context.Background(), "alpha")
	if len(list) != 1 || list[0].Status != backup.StatusFailed || !strings.Contains(list[0].Error, "permission denied") {
		t.Fatalf("run rows: %+v", list)
	}
}

// Without a wired scheduler the Cloud Run tick fails loudly instead of
// falling through to an ECS client that cannot exist on GCP.
func TestSchedulerTick_CloudRunWithoutSchedulerIs500(t *testing.T) {
	ten, runs := seedTenantWithDB(t)
	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, EcsFactory: panickingEcs(t),
		Getenv: envMap(map[string]string{"K_SERVICE": "backup"}),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "in-process") {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
}

// Work beyond the budget is skipped and named, not started.
func TestSchedulerTick_CloudRunBudgetExhausted(t *testing.T) {
	d := &fakeDumper{payload: "x"}
	sch, _, ten, runs := inProcessScheduler(t, d)
	clock := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Sch: sch,
		Now:    func() time.Time { clock = clock.Add(time.Hour); return clock },
		Getenv: envMap(map[string]string{"K_SERVICE": "backup", "BACKUP_TICK_BUDGET": "1m"}),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if d.calls != 0 {
		t.Fatalf("dump started past the budget (%d calls)", d.calls)
	}
	if !strings.Contains(rr.Body.String(), "budget 1m0s exhausted") {
		t.Fatalf("budget skip not reported: %s", rr.Body.String())
	}
}

// Run Now on Cloud Run is in-process even with ECS env present.
func TestBackupNow_CloudRunIsInProcess(t *testing.T) {
	restore := setupTickEnv(t)
	defer restore()
	t.Setenv("K_SERVICE", "backup")
	d := &fakeDumper{payload: "now"}
	sch, _, ten, runs := inProcessScheduler(t, d)
	r := backupNowRouter(BackupNowConfig{Sch: sch, Tenants: ten, Runs: runs, EcsFactory: panickingEcs(t)})
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/tenants/alpha/backup-now", nil))
	if rr.Code != http.StatusAccepted || d.calls != 1 {
		t.Fatalf("got %d calls=%d body=%s", rr.Code, d.calls, rr.Body.String())
	}
}
