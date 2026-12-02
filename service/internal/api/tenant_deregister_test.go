// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

// The in-memory and Mongo tenant stores return soft-deleted rows from List,
// so the tick itself must skip a deregistered tenant.
func TestSchedulerTick_SkipsDeregisteredTenant(t *testing.T) {
	restore := setupTickEnv(t)
	defer restore()
	store := tenant.NewInMemoryStore()
	for _, stack := range []string{"live", "gone"} {
		_ = store.Upsert(context.Background(), tenant.Record{StackName: stack, Resources: []tenant.Resource{
			{Name: "db", Connection: map[string]string{"driver": "mongodb", "uri": "mongodb://h/", "database": "db"}},
		}})
	}
	_ = store.SoftDelete(context.Background(), "gone")

	var started []string
	h := NewSchedulerTickHandler(SchedulerTickConfig{
		Tenants:    store,
		Runs:       scheduler.NewInMemoryRunStore(),
		MintWorker: func(string, string, time.Duration) (string, error) { return "worker-jwt", nil },
		AgentURL:   "https://backup.example.com",
		Ecs: &fakeEcs{runTask: func(_ context.Context, in *ecs.RunTaskInput, _ ...func(*ecs.Options)) (*ecs.RunTaskOutput, error) {
			started = append(started, aws.ToString(in.StartedBy))
			return &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:task")}}}, nil
		}},
		Now: func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tickRequest("/api/v1/scheduler/tick?force=true"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code %d, body %s", rec.Code, rec.Body.String())
	}
	if len(started) != 1 || started[0] != "schedule:live" {
		t.Fatalf("started %v, want only the live tenant", started)
	}
}
