// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/api"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/storage"
	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

const deregOperatorKey = "fedcba9876543210fedcba9876543210-operator"

type deregFixture struct {
	router  chi.Router
	tenants *tenant.InMemoryStore
	runs    *scheduler.InMemoryRunStore
	archive *storage.InMemoryStore
}

func newDeregFixture(t *testing.T) deregFixture {
	t.Helper()
	ctx := context.Background()
	f := deregFixture{tenants: tenant.NewInMemoryStore(), runs: scheduler.NewInMemoryRunStore(), archive: storage.NewInMemoryStore()}
	for _, stack := range []string{"stack-a", "stack-b"} {
		if err := f.tenants.Upsert(ctx, tenant.Record{StackName: stack, Resources: []tenant.Resource{{
			Type: "mongodb", Name: "db",
			Connection: map[string]string{"driver": "mongodb", "uri": "mongodb://backup-" + stack + ":pw@host/db"},
		}}}); err != nil {
			t.Fatal(err)
		}
		if err := f.runs.PutBackup(ctx, backup.BackupRun{ID: stack + "-run", TenantStack: stack, Status: backup.StatusSucceeded, S3Path: stack + "/archive.gz", StartedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.archive.Put(ctx, stack+"/archive.gz", strings.NewReader("dump")); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := api.NewSigningKeys(routesTestKey, deregOperatorKey)
	if err != nil {
		t.Fatal(err)
	}
	h := stubHandlers(t)
	h.TenantsDelete = api.TenantsDeleteByOp(
		api.TenantsDelete(api.TenantsDeleteConfig{Tenants: f.tenants, Runs: f.runs, Archive: f.archive}),
		api.TenantDeregister(f.tenants),
	)
	f.router = chi.NewRouter()
	mountAPI(f.router, keys, h)
	return f
}

func mintClaims(t *testing.T, key, op, tenantClaim, sub string) string {
	t.Helper()
	now := time.Now()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &api.Claims{
		Op: op, Tenant: tenantClaim,
		RegisteredClaims: jwt.RegisteredClaims{Subject: sub, IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute))},
	}).SignedString([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (f deregFixture) delete(stack, token string) int {
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/tenants/"+stack, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, req)
	return rr.Code
}

func (f deregFixture) record(t *testing.T, stack string) (tenant.Record, bool) {
	t.Helper()
	rec, ok, err := f.tenants.Get(context.Background(), stack)
	if err != nil {
		t.Fatal(err)
	}
	return rec, ok
}

func TestTenantDeregister_TokenForAnotherStackIsForbidden(t *testing.T) {
	f := newDeregFixture(t)
	cases := map[string]string{
		"sub and tenant of A":   mintClaims(t, routesTestKey, api.OpDeregister, "stack-a", "stack-a"),
		"sub of A, tenant of B": mintClaims(t, routesTestKey, api.OpDeregister, "stack-b", "stack-a"),
		"tenant of B, no sub":   mintClaims(t, routesTestKey, api.OpDeregister, "stack-b", ""),
		"register token of B":   mintClaims(t, routesTestKey, api.OpRegister, "stack-b", "stack-b"),
	}
	for name, tok := range cases {
		if got := f.delete("stack-b", tok); got != http.StatusForbidden {
			t.Errorf("%s: DELETE stack-b = %d, want 403", name, got)
		}
	}
	rec, ok := f.record(t, "stack-b")
	if !ok || rec.SoftDeleted || rec.Resources[0].Connection["uri"] == "" {
		t.Fatalf("stack-b must be untouched, got ok=%v %+v", ok, rec)
	}
}

func TestTenantDeregister_StopsTenantDropsCredentialsKeepsArchives(t *testing.T) {
	f := newDeregFixture(t)
	if got := f.delete("stack-a", mintClaims(t, routesTestKey, api.OpDeregister, "stack-a", "stack-a")); got != http.StatusOK {
		t.Fatalf("DELETE stack-a with its own deregister token = %d, want 200", got)
	}
	rec, ok := f.record(t, "stack-a")
	if !ok || !rec.SoftDeleted {
		t.Fatalf("stack-a must be soft-deleted, got ok=%v %+v", ok, rec)
	}
	if len(rec.Resources) != 1 || rec.Resources[0].Name != "db" {
		t.Fatalf("the resource must be kept, got %+v", rec.Resources)
	}
	want := map[string]string{"driver": "mongodb", "user": "backup-stack-a"}
	if got := rec.Resources[0].Connection; len(got) != len(want) || got["driver"] != want["driver"] || got["user"] != want["user"] {
		t.Errorf("credentials must be dropped and identifiers kept: got %v, want %v", got, want)
	}
	runs, err := f.runs.ListBackupsByTenant(context.Background(), "stack-a")
	if err != nil || len(runs) != 1 {
		t.Errorf("backup runs must survive, got %d (%v)", len(runs), err)
	}
	if _, err := f.archive.Get(context.Background(), "stack-a/archive.gz"); err != nil {
		t.Errorf("the archive must survive: %v", err)
	}
	if got := f.delete("stack-a", mintClaims(t, routesTestKey, api.OpDeregister, "stack-a", "stack-a")); got != http.StatusNotFound {
		t.Errorf("a second deregister = %d, want 404 (already gone)", got)
	}
}

func TestTenantDeregister_OperatorHardDeleteUnchanged(t *testing.T) {
	f := newDeregFixture(t)
	if got := f.delete("stack-a", mintClaims(t, deregOperatorKey, api.OpOperator, "", "operator")); got != http.StatusOK {
		t.Fatalf("operator DELETE = %d, want 200", got)
	}
	if _, ok := f.record(t, "stack-a"); ok {
		t.Error("operator delete must remove the tenant row")
	}
	if runs, _ := f.runs.ListBackupsByTenant(context.Background(), "stack-a"); len(runs) != 0 {
		t.Errorf("operator delete must remove runs, got %d", len(runs))
	}
	if _, err := f.archive.Get(context.Background(), "stack-a/archive.gz"); err == nil {
		t.Error("operator delete must remove archives")
	}
	if got := f.delete("stack-b", mintClaims(t, routesTestKey, api.OpOperator, "", "operator")); got != http.StatusUnauthorized {
		t.Errorf("an operator token signed with the tenant key = %d, want 401", got)
	}
}
