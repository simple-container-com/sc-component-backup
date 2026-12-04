// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/api"
)

const routesTestKey = "0123456789abcdef0123456789abcdef-routes-test"

// reached is a status no real handler returns, so a 299 proves the
// request got past auth into the handler.
const reached = 299

func stubHandlers(t *testing.T) apiHandlers {
	t.Helper()
	var h apiHandlers
	v := reflect.ValueOf(&h).Elem()
	stub := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(reached) })
	for i := 0; i < v.NumField(); i++ {
		v.Field(i).Set(reflect.ValueOf(stub))
	}
	return h
}

func mintHS(t *testing.T, key, op string) string {
	t.Helper()
	if op == api.OpRegister || op == api.OpDeregister {
		key = pkDerive(key, "project-a")
	}
	now := time.Now()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &api.Claims{
		Op:      op,
		Tenant:  "consumer-a",
		Project: "project-a",
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute)),
		},
	}).SignedString([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func routesRouter(t *testing.T) chi.Router {
	t.Helper()
	r := chi.NewRouter()
	mountAPI(r, api.SigningKeys{Tenant: []byte(routesTestKey)}, stubHandlers(t))
	return r
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

func call(r http.Handler, method, route string, headers map[string]string) int {
	req := httptest.NewRequest(method, pathParam.ReplaceAllString(route, "x1"), nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr.Code
}

// allowedOps is the authorization table. A route missing here fails the
// test, so a new route cannot ship without an explicit op decision.
var allowedOps = map[string][]string{
	"POST /api/v1/tenants/register":            {api.OpRegister},
	"POST /api/v1/scheduler/tick":              {api.OpScheduler, api.OpOperator},
	"POST /api/v1/internal/runs/{id}/complete": {api.OpWorker},
	"DELETE /api/v1/tenants/{name}":            {api.OpOperator, api.OpDeregister},
}

// TestMountAPI_EveryRouteChecksOp walks the real route table: each token
// class reaches exactly the routes it is allowed on and gets 403 on every
// other one. The consumer's BACKUP_TOKEN (op register) must not reach a
// single admin or internal route.
func TestMountAPI_EveryRouteChecksOp(t *testing.T) {
	r := routesRouter(t)
	ops := []string{api.OpOperator, api.OpRegister, api.OpDeregister, api.OpScheduler, api.OpWorker, "event", ""}
	routes := 0
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes++
		allowed, special := allowedOps[method+" "+route]
		if !special {
			allowed = []string{api.OpOperator}
		}
		for _, op := range ops {
			want := http.StatusForbidden
			for _, a := range allowed {
				if a == op {
					want = reached
				}
			}
			got := call(r, method, route, map[string]string{"Authorization": "Bearer " + mintHS(t, routesTestKey, op)})
			if got != want {
				t.Errorf("%s %s with op %q: got %d, want %d", method, route, op, got, want)
			}
		}
		if got := call(r, method, route, nil); got != http.StatusUnauthorized {
			t.Errorf("%s %s without a token: got %d, want 401", method, route, got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := reflect.TypeOf(apiHandlers{}).NumField(); routes != want {
		t.Fatalf("walked %d routes, apiHandlers has %d fields", routes, want)
	}
	for k := range allowedOps {
		found := false
		_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			if method+" "+route == k {
				found = true
			}
			return nil
		})
		if !found {
			t.Errorf("allowedOps names %q but it is not mounted", k)
		}
	}
}

func rs256Token(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": "https://accounts.google.com", "aud": "https://svc.run.app", "op": api.OpOperator,
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(k)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// TestMountAPI_SCAuthorizationHeader pins CONTRACT section 8 on a real
// route: X-SC-Authorization, when present, is the only credential.
func TestMountAPI_SCAuthorizationHeader(t *testing.T) {
	r := routesRouter(t)
	const tick = "/api/v1/scheduler/tick"
	sched := mintHS(t, routesTestKey, api.OpScheduler)
	oidc := rs256Token(t)
	cases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"valid X-SC alone", map[string]string{"X-SC-Authorization": "Bearer " + sched}, reached},
		{"valid X-SC with Google OIDC in Authorization", map[string]string{"X-SC-Authorization": "Bearer " + sched, "Authorization": "Bearer " + oidc}, reached},
		{"invalid X-SC does not fall back to valid Authorization", map[string]string{"X-SC-Authorization": "Bearer " + mintHS(t, "wrong-key-wrong-key-wrong-key-wrong", api.OpScheduler), "Authorization": "Bearer " + sched}, http.StatusUnauthorized},
		{"malformed X-SC (no Bearer) does not fall back", map[string]string{"X-SC-Authorization": sched, "Authorization": "Bearer " + sched}, http.StatusUnauthorized},
		{"empty X-SC does not fall back", map[string]string{"X-SC-Authorization": "", "Authorization": "Bearer " + sched}, http.StatusUnauthorized},
		{"absent X-SC uses Authorization", map[string]string{"Authorization": "Bearer " + sched}, reached},
		{"Google OIDC alone is not an app JWT", map[string]string{"Authorization": "Bearer " + oidc}, http.StatusUnauthorized},
		{"X-SC with a register token is still op-checked", map[string]string{"X-SC-Authorization": "Bearer " + mintHS(t, routesTestKey, api.OpRegister)}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tick, strings.NewReader("{}"))
			for k, v := range tc.headers {
				req.Header[http.CanonicalHeaderKey(k)] = []string{v}
			}
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != tc.want {
				t.Fatalf("got %d, want %d", rr.Code, tc.want)
			}
		})
	}
}
