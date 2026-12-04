// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package prune

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/project"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/storage"
)

var t0 = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

type fixture struct {
	runs    *scheduler.InMemoryRunStore
	archive *storage.InMemoryStore
	projs   project.Store
	pr      *Pruner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{runs: scheduler.NewInMemoryRunStore(), archive: storage.NewInMemoryStore(), projs: project.NewInMemoryStore()}
	f.pr = &Pruner{Runs: f.runs, Projects: f.projs, Archive: f.archive, Now: func() time.Time { return t0 }}
	return f
}

// seed lands a succeeded run finished `age` ago, with a REAL archive key
// in the shape the default path template writes (RFC3339 with hyphens),
// which the compact-timestamp key parser does not read.
func (f *fixture) seed(t *testing.T, tenant, resource string, age time.Duration) backup.BackupRun {
	t.Helper()
	fin := t0.Add(-age)
	id := fmt.Sprintf("%s-%s-%d", tenant, resource, int64(age/time.Minute))
	key := fmt.Sprintf("%s/%s/%s-%s.archive.gz", tenant, fin.Format("2006/01/02"), resource, fin.Format("2006-01-02T15-04-05Z"))
	if _, err := f.archive.Put(context.Background(), key, bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	r := backup.BackupRun{ID: id, TenantStack: tenant, ResourceName: resource, Status: backup.StatusSucceeded,
		StartedAt: fin.Add(-time.Minute), FinishedAt: fin, S3Path: key, SizeBytes: 1}
	if err := f.runs.PutBackup(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fixture) exists(t *testing.T, key string) bool {
	t.Helper()
	objs, _ := f.archive.List(context.Background(), key)
	return len(objs) > 0
}

func TestProject_SevenDayWindowDeletesOlderOnly(t *testing.T) {
	f := newFixture(t)
	day := 24 * time.Hour
	fresh := f.seed(t, "svc", "db", 2*time.Hour)
	edge := f.seed(t, "svc", "db", 6*day+23*time.Hour)
	old := f.seed(t, "svc", "db", 16*day) // ~18 Nov relative to 4 Dec
	older := f.seed(t, "svc", "db", 40*day)

	res, err := f.pr.Project(context.Background(), "svc", false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 2 || res.Failed != 0 {
		t.Fatalf("deleted=%d failed=%d, want 2/0: %+v", res.Deleted, res.Failed, res)
	}
	for _, k := range []string{fresh.S3Path, edge.S3Path} {
		if !f.exists(t, k) {
			t.Errorf("%s was deleted, inside the 7d window", k)
		}
	}
	for _, k := range []string{old.S3Path, older.S3Path} {
		if f.exists(t, k) {
			t.Errorf("%s survived, outside the 7d window", k)
		}
	}
	got, _ := f.runs.GetBackup(context.Background(), old.ID)
	if got.S3Path != "" || got.PrunedAt.IsZero() {
		t.Errorf("pruned row not cleared: %+v", got)
	}
}

func TestProject_DryRunDeletesNothing(t *testing.T) {
	f := newFixture(t)
	f.seed(t, "svc", "db", time.Hour)
	old := f.seed(t, "svc", "db", 20*24*time.Hour)
	res, err := f.pr.Project(context.Background(), "svc", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Expired) != 1 || res.Expired[0].Key != old.S3Path || res.Deleted != 0 {
		t.Fatalf("dry run plan wrong: %+v", res)
	}
	if !f.exists(t, old.S3Path) {
		t.Fatal("dry run deleted the archive")
	}
}

func TestProject_NewestAlwaysSurvives(t *testing.T) {
	f := newFixture(t)
	// Backups stopped 30 days ago: nothing is inside the window, but the
	// only restore point must not be deleted.
	only := f.seed(t, "svc", "db", 30*24*time.Hour)
	older := f.seed(t, "svc", "db", 31*24*time.Hour)
	res, _ := f.pr.Project(context.Background(), "svc", false)
	if res.Deleted != 1 || !f.exists(t, only.S3Path) || f.exists(t, older.S3Path) {
		t.Fatalf("newest must survive: %+v", res)
	}
}

func TestProject_PerResourceAndPerTenant(t *testing.T) {
	f := newFixture(t)
	a := f.seed(t, "svc", "a", 30*24*time.Hour) // newest of a: kept
	b := f.seed(t, "svc", "b", 30*24*time.Hour) // newest of b: kept
	other := f.seed(t, "other", "db", 90*24*time.Hour)
	if _, err := f.pr.Project(context.Background(), "svc", false); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{a.S3Path, b.S3Path, other.S3Path} {
		if !f.exists(t, k) {
			t.Errorf("%s deleted; resources and tenants are judged independently", k)
		}
	}
}

func TestProject_NeverTouchesUnrecordedObjects(t *testing.T) {
	f := newFixture(t)
	f.seed(t, "svc", "db", time.Hour)
	f.seed(t, "svc", "db", 20*24*time.Hour)
	for _, k := range []string{"_meta/runs/svc/x.json", "svc/uploaded-by-operator.archive.gz"} {
		_, _ = f.archive.Put(context.Background(), k, bytes.NewReader([]byte("y")))
	}
	if _, err := f.pr.Project(context.Background(), "svc", false); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"_meta/runs/svc/x.json", "svc/uploaded-by-operator.archive.gz"} {
		if !f.exists(t, k) {
			t.Errorf("%s deleted though no run row records it", k)
		}
	}
}

func TestProject_FailedAndPendingRunsIgnored(t *testing.T) {
	f := newFixture(t)
	f.seed(t, "svc", "db", time.Hour)
	_ = f.runs.PutBackup(context.Background(), backup.BackupRun{ID: "f", TenantStack: "svc", ResourceName: "db",
		Status: backup.StatusFailed, FinishedAt: t0.Add(-99 * 24 * time.Hour)})
	res, err := f.pr.Project(context.Background(), "svc", false)
	if err != nil || len(res.Expired) != 0 {
		t.Fatalf("err=%v %+v", err, res)
	}
}

func TestProject_ProjectPolicyIsHonoured(t *testing.T) {
	f := newFixture(t)
	if _, err := f.projs.Create(context.Background(), project.Config{Name: "svc", Engine: "mongodb", Retention: project.Retention{Days: 30}}); err != nil {
		t.Fatal(err)
	}
	mid := f.seed(t, "svc", "db", 20*24*time.Hour) // outside 7d, inside 30d
	f.seed(t, "svc", "db", time.Hour)
	res, _ := f.pr.Project(context.Background(), "svc", false)
	if res.Deleted != 0 || !f.exists(t, mid.S3Path) {
		t.Fatalf("30d policy ignored: %+v", res)
	}
}

func TestProject_ZeroPolicyFallsBackToDefault(t *testing.T) {
	f := newFixture(t)
	if _, err := f.projs.Create(context.Background(), project.Config{Name: "svc", Engine: "mongodb"}); err != nil {
		t.Fatal(err)
	}
	if got := f.pr.Policy(context.Background(), "svc"); got.Days != 7 {
		t.Fatalf("policy=%+v, want 7d default", got)
	}
}

func TestProject_CapsDeletesPerCall(t *testing.T) {
	f := newFixture(t)
	f.seed(t, "svc", "db", time.Hour)
	for i := 0; i < MaxDeletesPerCall+25; i++ {
		f.seed(t, "svc", "db", 10*24*time.Hour+time.Duration(i)*time.Minute)
	}
	res, _ := f.pr.Project(context.Background(), "svc", false)
	if res.Deleted != MaxDeletesPerCall || res.Remaining != 25 {
		t.Fatalf("deleted=%d remaining=%d", res.Deleted, res.Remaining)
	}
	res, _ = f.pr.Project(context.Background(), "svc", false)
	if res.Deleted != 25 || res.Remaining != 0 {
		t.Fatalf("second call deleted=%d remaining=%d", res.Deleted, res.Remaining)
	}
}

func TestProject_SharedKeyIsKeptWhileAnyRowWantsIt(t *testing.T) {
	f := newFixture(t)
	fresh := f.seed(t, "svc", "db", time.Hour)
	old := f.seed(t, "svc", "db", 20*24*time.Hour)
	// A second, in-window row points at the old archive's key.
	dup := fresh
	dup.ID, dup.S3Path = "dup", old.S3Path
	_ = f.runs.PutBackup(context.Background(), dup)
	f.pr.Project(context.Background(), "svc", false)
	if !f.exists(t, old.S3Path) {
		t.Fatal("deleted a key an in-window run still references")
	}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeEnforce, "garbage": ModeDryRun, "enforce": ModeEnforce, "ENFORCE": ModeEnforce, "off": ModeOff, "dry-run": ModeDryRun} {
		if got := ParseMode(in); got != want {
			t.Errorf("ParseMode(%q)=%s want %s", in, got, want)
		}
	}
}
