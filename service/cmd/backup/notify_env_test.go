// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import "testing"

func TestNotifyWiringFromEnv(t *testing.T) {
	t.Setenv("NOTIFY_URL", "")
	t.Setenv("NOTIFY_TOKEN", "")
	t.Setenv("SC_NOTIFY_URL", "http://notifier.ns.svc.cluster.local:8080")
	t.Setenv("SC_NOTIFY_TOKEN", "consumer-token")
	url, token := notifyWiringFromEnv()
	if url != "http://notifier.ns.svc.cluster.local:8080" || token != "consumer-token" {
		t.Fatalf("uses: wiring not read: %q %q", url, token)
	}

	t.Setenv("NOTIFY_URL", "https://explicit.example.com")
	t.Setenv("NOTIFY_TOKEN", "explicit-token")
	url, token = notifyWiringFromEnv()
	if url != "https://explicit.example.com" || token != "explicit-token" {
		t.Fatalf("explicit notify config must win: %q %q", url, token)
	}
}
