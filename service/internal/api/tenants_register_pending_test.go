// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

func registerBody(t *testing.T, store tenant.Store, body map[string]any) int {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/tenants/register", JWTMiddleware([]byte(testKey))(TenantsRegister(store)))
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/api/v1/tenants/register", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+mintTestJWT(t, "app--staging"))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr.Code
}

func res(cluster string) map[string]any {
	return map[string]any{"type": "db", "name": "app--staging-" + cluster, "connection": map[string]string{"driver": "postgres", "cluster": cluster}}
}

// A deploy where SC core happened to run the backup before scc-pg sends
// mongo only plus pendingResources [scc-pg]: the Postgres resource a
// previous deploy registered must survive, and nothing else is kept.
func TestTenantsRegister_PendingResourcesAreKept(t *testing.T) {
	RegisterTestingT(t)
	store := tenant.NewInMemoryStore()
	Expect(registerBody(t, store, map[string]any{"stackName": "app--staging", "resources": []any{res("scc-mongo"), res("scc-pg"), res("old-db")}})).To(Equal(200))

	Expect(registerBody(t, store, map[string]any{
		"stackName": "app--staging", "resources": []any{res("scc-mongo")},
		"pendingResources": []string{"scc-pg", "never-registered"},
	})).To(Equal(200))

	got, _, _ := store.Get(context.Background(), "app--staging")
	var clusters []string
	for _, r := range got.Resources {
		clusters = append(clusters, r.Connection["cluster"])
	}
	Expect(clusters).To(ConsistOf("scc-mongo", "scc-pg"))
	Expect(got.PendingResources).To(BeEmpty())
}
