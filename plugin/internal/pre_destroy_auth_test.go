// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
)

const pdKey = "0123456789abcdef0123456789abcdef-predestroy"

// operatorOnlyTenants mimics the service: GET /api/v1/tenants is
// RequireOp(operator), anything else gets 403.
func operatorOnlyTenants(t *testing.T, served *atomic.Int32) *httptest.Server {
	t.Helper()
	return operatorOnlyTenantsWithKey(t, served, pdKey)
}

func operatorOnlyTenantsWithKey(t *testing.T, served *atomic.Int32, key string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, err := jwt.Parse(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), func(*jwt.Token) (any, error) { return []byte(key), nil })
		if err != nil || r.URL.Path != "/api/v1/tenants" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if op, _ := tok.Claims.(jwt.MapClaims)["op"].(string); op != "operator" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		served.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"count": 0, "tenants": []any{}})
	}))
}

func outputValue(s string) []byte {
	b, _ := json.Marshal(map[string]any{"value": s, "secret": false})
	return b
}

func runCleanup(t *testing.T, outputs map[string][]byte) int32 {
	t.Helper()
	var dial atomic.Int32
	peer := func(context.Context) (*scPlugin.PeerClient, error) {
		dial.Add(1)
		return nil, errors.New("no peer in tests")
	}
	cleanupOneComponent(t.Context(), scPlugin.NewPublisher(0), "my-backup", "staging", outputs, peer)
	return dial.Load()
}

// TestPreDestroy_CleanupAuthenticatesAsOperator: the tenants list is
// operator-only, so cleanup with a register token never got past 403 and
// every scoped user leaked.
func TestPreDestroy_CleanupAuthenticatesAsOperator(t *testing.T) {
	var served atomic.Int32
	srv := operatorOnlyTenants(t, &served)
	defer srv.Close()

	dialed := runCleanup(t, map[string][]byte{
		"my-backup-signing-key": outputValue(pdKey),
		"my-backup-service-url": outputValue(srv.URL),
	})
	if served.Load() != 1 || dialed != 1 {
		t.Fatalf("tenants list served=%d peer dialed=%d, want 1/1 (cleanup must pass the operator check)", served.Load(), dialed)
	}
}

// TestPreDestroy_CloudRunURLFallback: with the placeholder service URL,
// the cloudrun template's own per-component export is used.
func TestPreDestroy_CloudRunURLFallback(t *testing.T) {
	var served atomic.Int32
	srv := operatorOnlyTenants(t, &served)
	defer srv.Close()

	runCleanup(t, map[string][]byte{
		"my-backup-signing-key":                     outputValue(pdKey),
		"my-backup-service-url":                     outputValue("unset-pre-slice-1a"),
		"infra-my-observatory-staging-cloudrun-url": outputValue("http://127.0.0.1:1/wrong-component"),
		"infra-my-backup-staging-cloudrun-url":      outputValue(srv.URL),
	})
	if served.Load() != 1 {
		t.Fatalf("tenants list served=%d, want 1 via infra-my-backup-staging-cloudrun-url", served.Load())
	}
}

// TestPreDestroy_UsesOperatorKeyWhenExported: with operatorSigningKey set the
// service only accepts op=operator signed with it, not with signingKey.
func TestPreDestroy_UsesOperatorKeyWhenExported(t *testing.T) {
	const opKey = "fedcba9876543210fedcba9876543210-operator"
	var served atomic.Int32
	srv := operatorOnlyTenantsWithKey(t, &served, opKey)
	defer srv.Close()

	outputs := map[string][]byte{
		"my-backup-signing-key":  outputValue(pdKey),
		"my-backup-operator-key": outputValue(opKey),
		"my-backup-service-url":  outputValue(srv.URL),
	}
	if got := discoverComponentPrefixes(outputs); len(got) != 1 || got[0] != "my-backup" {
		t.Fatalf("prefixes = %v, want [my-backup]", got)
	}
	runCleanup(t, outputs)
	if served.Load() != 1 {
		t.Fatalf("tenants list served=%d, want 1 (operator token must be signed with the operator key)", served.Load())
	}
}
