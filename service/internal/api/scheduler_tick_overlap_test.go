// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup/driver"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/storage"
)

type blockingDumper struct {
	fakeDumper
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingDumper) Dump(ctx context.Context, c driver.ConnectionSpec, out io.Writer) error {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return b.fakeDumper.Dump(ctx, c, out)
}

// A long-lived host without ECS env dumps in-process, like Run Now,
// instead of 500ing on the missing Fargate config.
func TestSchedulerTick_LongLivedHostDumpsInProcess(t *testing.T) {
	for _, k := range []string{"BACKUP_ECS_CLUSTER_NAME", "BACKUP_ECS_TASK_FAMILY", "BACKUP_ECS_SUBNETS"} {
		t.Setenv(k, "")
	}
	d := &fakeDumper{payload: "vm"}
	sch, _, ten, runs := inProcessScheduler(t, d)
	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Sch: sch, EcsFactory: panickingEcs(t),
		Getenv: envMap(map[string]string{}),
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick"))
	if rr.Code != http.StatusAccepted || !strings.Contains(rr.Body.String(), `"dispatch":"inprocess"`) || d.calls != 1 {
		t.Fatalf("got %d calls=%d: %s", rr.Code, d.calls, rr.Body.String())
	}
}

// Two ticks on one instance never dump side by side: the second answers
// alreadyRunning at once.
func TestSchedulerTick_OverlappingInProcessTickIsRefused(t *testing.T) {
	d := &blockingDumper{fakeDumper: fakeDumper{payload: "x"}, started: make(chan struct{}), release: make(chan struct{})}
	ten, runs := seedTenantWithDB(t)
	fs, err := storage.NewFSStore(context.Background(), storage.FSConfig{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	sch := scheduler.New(scheduler.Config{}, ten, runs, fs, slog.New(slog.NewTextHandler(io.Discard, nil)),
		func(string) (driver.Driver, error) { return d, nil })
	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Sch: sch,
		Getenv: envMap(map[string]string{"K_SERVICE": "backup"}),
	})
	first := make(chan *httptest.ResponseRecorder)
	go func() {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick?force=true"))
		first <- rr
	}()
	<-d.started
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, tickRequest("/api/v1/scheduler/tick?force=true"))
	var body map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	close(d.release)
	done := <-first
	if rr.Code != http.StatusAccepted || body["alreadyRunning"] != true {
		t.Fatalf("overlapping tick: %d %s", rr.Code, rr.Body.String())
	}
	if done.Code != http.StatusAccepted || !strings.Contains(done.Body.String(), `"firedCount":1`) {
		t.Fatalf("first tick: %d %s", done.Code, done.Body.String())
	}
}

// After the caller disconnects (Scheduler attempt deadline, operator
// Ctrl-C) Cloud Run throttles CPU: no new dump may start.
func TestSchedulerTick_NoNewDumpAfterCallerLeft(t *testing.T) {
	d := &fakeDumper{payload: "x"}
	sch, _, ten, runs := inProcessScheduler(t, d)
	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants: ten, Runs: runs, Sch: sch,
		Getenv: envMap(map[string]string{"K_SERVICE": "backup"}),
	})
	req := tickRequest("/api/v1/scheduler/tick?force=true")
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req.WithContext(ctx))
	if d.calls != 0 || !strings.Contains(rr.Body.String(), "caller disconnected") {
		t.Fatalf("calls=%d body=%s", d.calls, rr.Body.String())
	}
}
