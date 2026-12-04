// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

const bdStack = "app--staging"

type bdFixture struct {
	store *tenant.InMemoryStore
	h     http.Handler
}

func newBD(legacy bool) *bdFixture {
	store := tenant.NewInMemoryStore()
	r := chi.NewRouter()
	r.Use(KeyedJWTMiddleware(tkKeys(legacy)))
	r.Post("/api/v1/tenants/register", TenantsRegister(store))
	r.Delete("/api/v1/tenants/{name}", TenantsDeleteByOp(
		TenantsDelete(TenantsDeleteConfig{Tenants: store, Runs: scheduler.NewInMemoryRunStore()}),
		TenantDeregister(store)).ServeHTTP)
	return &bdFixture{store: store, h: r}
}

func (f *bdFixture) do(method, path, token string, body any) int {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec.Code
}

func (f *bdFixture) register(token string) int {
	return f.do("POST", "/api/v1/tenants/register", token, map[string]any{
		"stackName": bdStack, "version": "v1", "project": "forged",
		"resources": []map[string]any{{"type": "mongodb", "name": "db", "connection": map[string]string{"driver": "mongodb", "uri": "mongodb://h/"}}},
	})
}

func (f *bdFixture) deregister(token string) int {
	return f.do("DELETE", "/api/v1/tenants/"+bdStack, token, nil)
}

func (f *bdFixture) bound(t *testing.T) (string, bool) {
	t.Helper()
	rec, found, err := f.store.Get(context.Background(), bdStack)
	if err != nil || !found {
		t.Fatalf("record for %s: found=%v err=%v", bdStack, found, err)
	}
	return rec.Project, rec.SoftDeleted
}

func bdTok(t *testing.T, op, project string) string {
	return tkMint(t, tkProjectKey(project), op, bdStack, project)
}

func TestBinding_FirstRegisterBinds(t *testing.T) {
	f := newBD(false)
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("first register got %d, want 200", code)
	}
	if p, _ := f.bound(t); p != "project-a" {
		t.Errorf("bound project = %q, want project-a (the body's project is ignored)", p)
	}
}

func TestBinding_FirstDeregisterBinds(t *testing.T) {
	f := newBD(true)
	if code := f.register(tkMint(t, []byte(tkMaster), OpRegister, bdStack, "")); code != http.StatusOK {
		t.Fatalf("legacy register got %d, want 200", code)
	}
	if code := f.deregister(bdTok(t, OpDeregister, "project-a")); code != http.StatusOK {
		t.Fatalf("deregister got %d, want 200", code)
	}
	if p, gone := f.bound(t); p != "project-a" || !gone {
		t.Errorf("after deregister bound=%q soft-deleted=%v, want project-a and soft-deleted", p, gone)
	}
}

func TestBinding_OtherProjectRejected(t *testing.T) {
	logs := tkLogs(t)
	f := newBD(true)
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("project-a register got %d, want 200", code)
	}
	for name, call := range map[string]func() int{
		"register":   func() int { return f.register(bdTok(t, OpRegister, "project-b")) },
		"deregister": func() int { return f.deregister(bdTok(t, OpDeregister, "project-b")) },
	} {
		logs.Reset()
		if code := call(); code != http.StatusForbidden {
			t.Errorf("%s with a valid project-b token for a project-a tenant got %d, want 403", name, code)
		}
		if l := logs.String(); !strings.Contains(l, "tenant="+bdStack) || !strings.Contains(l, "bound_project=project-a") || !strings.Contains(l, "token_project=project-b") {
			t.Errorf("%s: rejection logged %q, want tenant, bound and token project", name, l)
		}
		if p, gone := f.bound(t); p != "project-a" || gone {
			t.Errorf("%s: after rejection bound=%q soft-deleted=%v, want project-a and live", name, p, gone)
		}
	}
	// Control: the bound project still passes.
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Errorf("project-a register after rejections got %d, want 200", code)
	}
}

func TestBinding_LegacyDoesNotBind(t *testing.T) {
	f := newBD(true)
	if code := f.register(tkMint(t, []byte(tkMaster), OpRegister, bdStack, "project-a")); code != http.StatusOK {
		t.Fatalf("legacy register got %d, want 200", code)
	}
	if p, _ := f.bound(t); p != "" {
		t.Errorf("legacy register bound the tenant to %q, want no binding", p)
	}
	if code := f.register(bdTok(t, OpRegister, "project-b")); code != http.StatusOK {
		t.Fatalf("project-b register after a legacy one got %d, want 200", code)
	}
	// A legacy token is not held to the binding and does not move it.
	if code := f.register(tkMint(t, []byte(tkMaster), OpRegister, bdStack, "project-a")); code != http.StatusOK {
		t.Errorf("legacy register on a bound tenant got %d, want 200", code)
	}
	if p, _ := f.bound(t); p != "project-b" {
		t.Errorf("legacy register moved the binding to %q, want project-b", p)
	}
}

func TestBinding_SoftDeleteKeepsBinding(t *testing.T) {
	f := newBD(false)
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("register got %d, want 200", code)
	}
	if code := f.deregister(bdTok(t, OpDeregister, "project-a")); code != http.StatusOK {
		t.Fatalf("deregister got %d, want 200", code)
	}
	if p, gone := f.bound(t); p != "project-a" || !gone {
		t.Fatalf("after deregister bound=%q soft-deleted=%v, want project-a and soft-deleted", p, gone)
	}
	if code := f.register(bdTok(t, OpRegister, "project-b")); code != http.StatusForbidden {
		t.Errorf("project-b revive got %d, want 403", code)
	}
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Errorf("project-a revive got %d, want 200", code)
	}
	if p, gone := f.bound(t); p != "project-a" || gone {
		t.Errorf("after revive bound=%q soft-deleted=%v, want project-a and live", p, gone)
	}
}

func TestBinding_OperatorHardDeleteUnbinds(t *testing.T) {
	f := newBD(false)
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("register got %d, want 200", code)
	}
	if code := f.deregister(tkMint(t, []byte(tkMaster), OpOperator, "", "")); code != http.StatusOK {
		t.Fatalf("operator delete got %d, want 200", code)
	}
	if code := f.register(bdTok(t, OpRegister, "project-b")); code != http.StatusOK {
		t.Fatalf("project-b register after hard delete got %d, want 200", code)
	}
	if p, _ := f.bound(t); p != "project-b" {
		t.Errorf("bound project = %q, want project-b", p)
	}
}
