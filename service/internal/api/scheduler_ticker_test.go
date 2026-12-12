// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"net/http"
	"testing"
	"time"
)

func TestTickIntervalFromEnv(t *testing.T) {
	env := func(v string) func(string) string { return func(string) string { return v } }
	for _, v := range []string{"", "0", "  "} {
		if d, err := TickIntervalFromEnv(env(v)); err != nil || d != 0 {
			t.Fatalf("%q: want off, got %v %v", v, d, err)
		}
	}
	if d, err := TickIntervalFromEnv(env("2m")); err != nil || d != 2*time.Minute {
		t.Fatalf("2m: got %v %v", d, err)
	}
	for _, v := range []string{"soon", "10ms"} {
		if _, err := TickIntervalFromEnv(env(v)); err == nil {
			t.Fatalf("%q: want error", v)
		}
	}
}

func TestRunTickOnceCallsAsScheduler(t *testing.T) {
	var op string
	runTickOnce(t.Context(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := ClaimsFromContext(r.Context()); c != nil {
			op = c.Op
		}
	}))
	if op != OpScheduler {
		t.Fatalf("op = %q, want %q", op, OpScheduler)
	}
}
