// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/api"
	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

const sentinelPW = "S3NT1NEL-pw-9f2c"

func leakyRecord() tenant.Record {
	return tenant.Record{
		StackName: "consumer-a",
		Resources: []tenant.Resource{
			{Type: "postgres", Name: "consumer-a", Connection: map[string]string{
				"driver": "postgres", "instance": "p:r:i", "user": "app", "password": sentinelPW, "database": "app",
			}},
			{Type: "mongodb", Name: "consumer-a", Connection: map[string]string{
				"driver": "mongodb", "uri": "mongodb+srv://backup-consumer-a:" + sentinelPW + "@cluster0.example.net/app",
			}},
			{Type: "postgres", Name: "dsn", Connection: map[string]string{
				"driver": "postgres", "dsn": "host=db user=app password=" + sentinelPW + " dbname=app",
			}},
		},
	}
}

func leakyHandlers(t *testing.T) apiHandlers {
	t.Helper()
	var h apiHandlers
	v := reflect.ValueOf(&h).Elem()
	leak := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tenants": []tenant.Record{leakyRecord()},
			"nested":  map[string]any{"apiToken": sentinelPW, "webhook_secret": sentinelPW},
		})
	})
	for i := 0; i < v.NumField(); i++ {
		v.Field(i).Set(reflect.ValueOf(leak))
	}
	return h
}

func opFor(method, route string) string {
	if ops, ok := allowedOps[method+" "+route]; ok {
		return ops[0]
	}
	return api.OpOperator
}

// TestMountAPI_NoCredentialInAnyJSONResponse: every mounted route, fed a
// handler that leaks a password, a URI password, a DSN password and
// token/secret fields, answers without the credential.
func TestMountAPI_NoCredentialInAnyJSONResponse(t *testing.T) {
	r := chi.NewRouter()
	mountAPI(r, api.SigningKeys{Tenant: []byte(routesTestKey)}, leakyHandlers(t))
	routes := 0
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes++
		req := httptest.NewRequest(method, pathParam.ReplaceAllString(route, "x1"), nil)
		req.Header.Set("Authorization", "Bearer "+mintHS(t, routesTestKey, opFor(method, route)))
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		body := rr.Body.String()
		if rr.Code != http.StatusOK {
			t.Errorf("%s %s: got %d, want 200 (body %q)", method, route, rr.Code, body)
		}
		if strings.Contains(body, sentinelPW) {
			t.Errorf("%s %s leaks a credential: %s", method, route, body)
		}
		if !strings.Contains(body, "backup-consumer-a:"+api.Redacted+"@cluster0") {
			t.Errorf("%s %s: URI user must survive redaction: %s", method, route, body)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if routes == 0 {
		t.Fatal("no routes walked")
	}

	rr := httptest.NewRecorder()
	leakyHandlers(t).TenantsList.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(rr.Body.String(), sentinelPW) {
		t.Fatal("negative control: the unmounted handler should expose the sentinel")
	}
}

// TestTenantsList_RealHandlerRedacts runs the production handler over a
// real store through mountAPI.
func TestTenantsList_RealHandlerRedacts(t *testing.T) {
	store := tenant.NewInMemoryStore()
	if err := store.Upsert(context.Background(), leakyRecord()); err != nil {
		t.Fatal(err)
	}
	h := stubHandlers(t)
	h.TenantsList = api.TenantsList(store)
	r := chi.NewRouter()
	mountAPI(r, api.SigningKeys{Tenant: []byte(routesTestKey)}, h)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants", nil)
	req.Header.Set("Authorization", "Bearer "+mintHS(t, routesTestKey, api.OpOperator))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d", rr.Code)
	}
	if strings.Contains(rr.Body.String(), sentinelPW) {
		t.Fatalf("GET /api/v1/tenants leaks the tenant password: %s", rr.Body.String())
	}
	var out struct {
		Tenants []tenant.Record `json:"tenants"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	c := out.Tenants[0].Resources[0].Connection
	if c["password"] != api.Redacted || c["password_set"] != "true" || c["user"] != "app" || c["instance"] != "p:r:i" {
		t.Fatalf("connection = %v", c)
	}
}
