// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"strings"
	"time"
)

// DispatchMode is where a backup dump runs.
type DispatchMode string

const (
	// DispatchFargate fires a one-shot ECS task per dump (AWS Lambda:
	// the function cannot hold a long dump in memory or in time).
	DispatchFargate DispatchMode = "fargate"
	// DispatchInProcess dumps inside the serving request (Cloud Run and
	// long-lived hosts). On Cloud Run the request is what keeps CPU
	// allocated, so the dump must finish before the response returns.
	DispatchInProcess DispatchMode = "inprocess"
)

// IsCloudRun reports a Cloud Run container: the SC cloudrun template sets
// SC_COMPUTE=cloudrun and Cloud Run itself sets K_SERVICE.
func IsCloudRun(getenv func(string) string) bool {
	return strings.EqualFold(getenv("SC_COMPUTE"), "cloudrun") || getenv("K_SERVICE") != ""
}

// DispatchModeFromEnv picks the dump dispatch. Cloud Run is always
// in-process, even if ECS env leaked in from AWS defaults; elsewhere a
// configured ECS cluster means Fargate, as before.
func DispatchModeFromEnv(getenv func(string) string) DispatchMode {
	if IsCloudRun(getenv) {
		return DispatchInProcess
	}
	if strings.TrimSpace(getenv("BACKUP_ECS_CLUSTER_NAME")) != "" {
		return DispatchFargate
	}
	return DispatchInProcess
}

// defaultTickBudget bounds the in-process dump work one tick performs.
// Cloud Scheduler's attempt deadline caps at 30 minutes and Cloud Run's
// request timeout at 60; work left over is picked up by the next tick.
const defaultTickBudget = 25 * time.Minute

// tickBudgetFromEnv reads BACKUP_TICK_BUDGET (Go duration).
func tickBudgetFromEnv(getenv func(string) string) time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(getenv("BACKUP_TICK_BUDGET"))); err == nil && d > 0 {
		return d
	}
	return defaultTickBudget
}
