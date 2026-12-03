// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/project"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/prune"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/storage"
)

// retentionEnv has one stale archive (16 days old) and one running run
// that is about to complete.
func retentionEnv(t *testing.T) (*scheduler.InMemoryRunStore, *storage.InMemoryStore, *prune.Pruner) {
	t.Helper()
	runs := scheduler.NewInMemoryRunStore()
	arch := storage.NewInMemoryStore()
	ctx := context.Background()
	stale := time.Now().UTC().Add(-16 * 24 * time.Hour)
	key := "alpha/2026/11/18/db1-2026-11-18T12-00-00Z.archive.gz"
	_, _ = arch.Put(ctx, key, bytes.NewReader([]byte("old")))
	_ = runs.PutBackup(ctx, backup.BackupRun{ID: "old", TenantStack: "alpha", ResourceName: "db1",
		Status: backup.StatusSucceeded, StartedAt: stale, FinishedAt: stale, S3Path: key, SizeBytes: 3})
	_ = runs.PutBackup(ctx, backup.BackupRun{ID: "r1", TenantStack: "alpha", ResourceName: "db1",
		Status: backup.StatusRunning, StartedAt: time.Now().UTC()})
	return runs, arch, &prune.Pruner{Runs: runs, Projects: project.NewInMemoryStore(), Archive: arch}
}

func completeOK(t *testing.T, runs scheduler.RunStore, pr *prune.Pruner, mode prune.Mode) {
	t.Helper()
	r := chi.NewRouter()
	r.Method(http.MethodPost, "/api/v1/internal/runs/{id}/complete",
		InternalRunComplete(InternalRunCompleteConfig{Runs: runs, Pruner: pr, PruneMode: mode}))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/runs/r1/complete",
		strings.NewReader(`{"status":"ok","s3_path":"alpha/new.archive.gz","bytes":5}`))
	req = req.WithContext(context.WithValue(req.Context(), claimsKey{}, &Claims{Op: OpWorker, RegisteredClaims: jwt.RegisteredClaims{Subject: "worker:r1"}}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("complete: %d %s", rr.Code, rr.Body)
	}
}

func hasObject(arch *storage.InMemoryStore, key string) bool {
	o, _ := arch.List(context.Background(), key)
	return len(o) > 0
}

func TestRunComplete_EnforcePrunesStaleArchive(t *testing.T) {
	runs, arch, pr := retentionEnv(t)
	completeOK(t, runs, pr, prune.ModeEnforce)
	if hasObject(arch, "alpha/2026/11/18/db1-2026-11-18T12-00-00Z.archive.gz") {
		t.Fatal("16-day-old archive survived a 7-day policy")
	}
	if got, _ := runs.GetBackup(context.Background(), "r1"); got.Status != backup.StatusSucceeded {
		t.Fatalf("run not succeeded: %s", got.Status)
	}
}

func TestRunComplete_DryRunAndOffDeleteNothing(t *testing.T) {
	for _, m := range []prune.Mode{prune.ModeDryRun, prune.ModeOff} {
		runs, arch, pr := retentionEnv(t)
		completeOK(t, runs, pr, m)
		if !hasObject(arch, "alpha/2026/11/18/db1-2026-11-18T12-00-00Z.archive.gz") {
			t.Fatalf("mode %s deleted an archive", m)
		}
	}
}

func TestPruneEndpoint_DryRunByDefault(t *testing.T) {
	runs, arch, pr := retentionEnv(t)
	completeOK(t, runs, pr, prune.ModeOff)
	cfg := &PruneConfig{Pruner: pr}
	r := chi.NewRouter()
	r.Post("/api/v1/projects/{name}/prune", cfg.Prune)

	call := func(q string) prune.Result {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/projects/alpha/prune"+q, nil))
		if rr.Code != 200 {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		var res prune.Result
		_ = json.Unmarshal(rr.Body.Bytes(), &res)
		return res
	}
	if res := call(""); !res.DryRun || len(res.Expired) != 1 || res.Deleted != 0 {
		t.Fatalf("default call must be a dry run listing the plan: %+v", res)
	}
	if !hasObject(arch, "alpha/2026/11/18/db1-2026-11-18T12-00-00Z.archive.gz") {
		t.Fatal("dry run deleted")
	}
	if res := call("?dry_run=false"); res.Deleted != 1 {
		t.Fatalf("explicit dry_run=false must delete: %+v", res)
	}
}

func TestValidateRetention(t *testing.T) {
	if validateRetention(projectRetentionBody{Days: 7}) != "" {
		t.Error("7 days is valid")
	}
	if validateRetention(projectRetentionBody{Days: -1}) == "" || validateRetention(projectRetentionBody{Days: 10001}) == "" {
		t.Error("out-of-range must be rejected")
	}
	if d := defaultedRetention(projectRetentionBody{}); d.Days != 7 {
		t.Errorf("omitted retention must become the 7-day default, got %+v", d)
	}
	if d := defaultedRetention(projectRetentionBody{Last: 3}); d.Days != 0 || d.Last != 3 {
		t.Errorf("an explicit policy must be kept as given, got %+v", d)
	}
}
