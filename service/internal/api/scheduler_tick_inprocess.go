// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"
)

// inProcessTick is the Cloud Run tick: there is no Fargate to hand a
// dump to and CPU is only allocated while a request is in flight, so due
// dumps run here, one at a time, inside the tick request.
//
// The work context is detached from the request so a Cloud Scheduler
// attempt deadline does not kill a dump half-way and leave a partial
// archive; it is bounded by BACKUP_TICK_BUDGET instead. Tenants not
// reached within the budget are reported as skipped and stay due, so the
// next tick picks them up.
//
// Once the caller is gone Cloud Run throttles CPU, so no NEW dump starts
// after the request context ends; the one in flight finishes. Only one
// in-process tick runs at a time: an overlapping tick answers 202 with
// alreadyRunning instead of queueing behind it.
func inProcessTick(w http.ResponseWriter, r *http.Request, cfg SchedulerTickConfig, running *sync.Mutex) {
	if cfg.Sch == nil {
		tickError(w, "in-process dispatch", errors.New("scheduler not wired (Cloud Run dumps in-process)"))
		return
	}
	if !running.TryLock() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"dispatch": string(DispatchInProcess), "alreadyRunning": true})
		return
	}
	defer running.Unlock()
	budget := tickBudgetFromEnv(cfg.Getenv)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), budget)
	defer cancel()

	tenants, err := cfg.Tenants.List(ctx)
	if err != nil {
		tickError(w, "list tenants", err)
		return
	}

	type ranDump struct {
		TenantStack string `json:"tenantStack"`
		Resource    string `json:"resource"`
		RunID       string `json:"runId,omitempty"`
		Status      string `json:"status,omitempty"`
		Error       string `json:"error,omitempty"`
	}
	ran := []ranDump{}
	skipped := []map[string]string{}
	force := r.URL.Query().Get("force") == "true"
	start := cfg.Now()

	for _, t := range tenants {
		if t.SoftDeleted {
			continue
		}
		if !force {
			due, why := tenantIsDue(ctx, cfg.Runs, t.StackName, resolveIntervalMinutes(ctx, cfg.Projects, t), start)
			if !due {
				skipped = append(skipped, map[string]string{"tenantStack": t.StackName, "reason": why})
				continue
			}
		}
		for _, res := range t.Resources {
			if res.Connection["driver"] == "" {
				continue
			}
			if r.Context().Err() != nil {
				skipped = append(skipped, map[string]string{
					"tenantStack": t.StackName, "resource": res.Name,
					"reason": "caller disconnected; next tick continues",
				})
				continue
			}
			if cfg.Now().Sub(start) >= budget || ctx.Err() != nil {
				skipped = append(skipped, map[string]string{
					"tenantStack": t.StackName, "resource": res.Name,
					"reason": "tick budget " + budget.String() + " exhausted; next tick continues",
				})
				continue
			}
			run, rerr := cfg.Sch.RunOnce(ctx, t.StackName, res.Name, "schedule")
			d := ranDump{TenantStack: t.StackName, Resource: res.Name, RunID: run.ID, Status: string(run.Status)}
			if rerr != nil {
				d.Error = rerr.Error()
			}
			ran = append(ran, d)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"dispatch":     string(DispatchInProcess),
		"force":        force,
		"tenants":      len(tenants),
		"budget":       budget.String(),
		"elapsed":      cfg.Now().Sub(start).Round(time.Millisecond).String(),
		"fired":        ran,
		"firedCount":   len(ran),
		"skipped":      skipped,
		"skippedCount": len(skipped),
	})
}
