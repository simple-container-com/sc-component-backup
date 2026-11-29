// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRedactString(t *testing.T) {
	for in, want := range map[string]string{
		"mongodb+srv://u:p%40ss@h/db":       "mongodb+srv://u:" + Redacted + "@h/db",
		"postgres://app:pw@10.0.0.1:5432/x": "postgres://app:" + Redacted + "@10.0.0.1:5432/x",
		"host=h password='a b' user=u":      "host=h password=" + Redacted + " user=u",
		"https://example.com/a?b=c":         "https://example.com/a?b=c",
		"mongodb://onlyuser@h/db":           "mongodb://onlyuser@h/db",
	} {
		if got := RedactString(in); got != want {
			t.Errorf("RedactString(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactSecrets_NonJSONPassesThrough(t *testing.T) {
	h := RedactSecrets(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://storage.example/x?X-Goog-Signature=abc")
		w.WriteHeader(http.StatusFound)
	}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusFound || rr.Header().Get("Location") == "" {
		t.Fatalf("redirect altered: %d %q", rr.Code, rr.Header().Get("Location"))
	}
}

func TestRedactSecrets_KeepsBooleansAndStatus(t *testing.T) {
	h := RedactSecrets(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"token_set":true,"token":"abc","uri_set":true}`))
	}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	want := `{"token":"[redacted]","token_set":true,"uri_set":true}` + "\n"
	if rr.Code != http.StatusAccepted || rr.Body.String() != want {
		t.Fatalf("got %d %q, want %q", rr.Code, rr.Body.String(), want)
	}
}
