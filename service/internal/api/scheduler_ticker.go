// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"
)

// TickIntervalFromEnv reads BACKUP_TICK_INTERVAL, the period of the
// in-process scheduler ticker. Unset, empty or "0" means off: on Lambda the
// runtime freezes background goroutines between invocations, so the tick is
// driven from outside there.
func TickIntervalFromEnv(getenv func(string) string) (time.Duration, error) {
	raw := strings.TrimSpace(getenv("BACKUP_TICK_INTERVAL"))
	if raw == "" || raw == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%q is not a Go duration (e.g. \"2m\"): %w", raw, err)
	}
	if d < time.Second {
		return 0, fmt.Errorf("%q is below the 1s minimum", raw)
	}
	return d, nil
}

// RunSchedulerTicker calls the scheduler tick handler every interval until
// ctx ends, as the scheduler principal: the same replication tick, stuck-run
// sweep and due-check as an external caller of POST /api/v1/scheduler/tick, so
// there is one code path. The handler's own in-process guard makes an
// overlapping tick answer "already running" instead of queueing.
func RunSchedulerTicker(ctx context.Context, every time.Duration, tick http.Handler) {
	slog.Info("scheduler ticker started", "interval", every.String())
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			runTickOnce(ctx, tick)
		}
	}
}

func runTickOnce(ctx context.Context, tick http.Handler) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scheduler/tick", strings.NewReader("{}"))
	req = req.WithContext(context.WithValue(ctx, claimsKey{}, &Claims{Op: OpScheduler}))
	rec := httptest.NewRecorder()
	tick.ServeHTTP(rec, req)
	if rec.Code >= 400 {
		slog.Warn("scheduler ticker: tick failed", "status", rec.Code, "body", truncateTickBody(rec.Body.String()))
	}
}

func truncateTickBody(s string) string {
	if len(s) > 300 {
		return s[:300] + "...(truncated)"
	}
	return s
}
