// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	. "github.com/onsi/gomega"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

func TestPreDestroy_FireAndForget(t *testing.T) {
	RegisterTestingT(t)

	pub := scPlugin.NewPublisher(0)
	req := &scpluginv1.PreDestroyRequest{
		Header:       &scpluginv1.RequestHeader{StackName: "smoke-backup", Environment: "smoke"},
		ResourceType: "sc-backup",
	}

	err := PreDestroy(t.Context(), pub, req)
	Expect(err).ToNot(HaveOccurred())
}

// mustNotBeCalled fails the test on any request: the component's own
// destroy holds no operator key and must not call the service.
func mustNotBeCalled(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("unexpected %s %s (Authorization %q)", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func componentDestroyReq(outputs map[string][]byte) *scpluginv1.PreDestroyRequest {
	return &scpluginv1.PreDestroyRequest{
		Header:       &scpluginv1.RequestHeader{StackName: "infra", Environment: "staging"},
		ResourceType: "sc-backup",
		StackOutputs: outputs,
	}
}

func TestPreDestroy_MarkerWarnsAndMakesNoCall(t *testing.T) {
	srv, hits := mustNotBeCalled(t)
	pub := scPlugin.NewPublisher(0)
	err := PreDestroy(t.Context(), pub, componentDestroyReq(map[string][]byte{
		"my-backup" + ComponentMarkerSuffix: outputJSON("true"),
		"my-backup-service-url":             outputJSON(srv.URL),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatalf("service called %d time(s)", hits.Load())
	}
	w := drain(pub, scpluginv1.LogSeverity_LOG_SEVERITY_WARN)
	if len(w) != 1 || !strings.Contains(w[0], `component "my-backup" are not cleaned up automatically`) || !strings.Contains(w[0], "GET /api/v1/tenants") {
		t.Fatalf("warnings = %q, want one scoped-user WARN for my-backup", w)
	}
}

func TestPreDestroy_LegacyKeyOutputsAreNotUsed(t *testing.T) {
	const sk, opk = "0123456789abcdef0123456789abcdef-legacy", "fedcba9876543210fedcba9876543210-legacy-op"
	srv, hits := mustNotBeCalled(t)
	pub := scPlugin.NewPublisher(0)
	err := PreDestroy(t.Context(), pub, componentDestroyReq(map[string][]byte{
		"my-backup-signing-key":  outputJSON(sk),
		"my-backup-operator-key": outputJSON(opk),
		"my-backup-service-url":  outputJSON(srv.URL),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatalf("service called %d time(s) with legacy key outputs present", hits.Load())
	}
	w := drain(pub, scpluginv1.LogSeverity_LOG_SEVERITY_WARN)
	if len(w) != 2 {
		t.Fatalf("warnings = %q, want the scoped-user WARN and the legacy-key WARN", w)
	}
	if !strings.Contains(w[0], `component "my-backup" are not cleaned up automatically`) {
		t.Errorf("first WARN = %q", w[0])
	}
	if !strings.Contains(w[1], "my-backup") || !strings.Contains(w[1], "next provision") || !strings.Contains(w[1], "Rotate signingKey and operatorSigningKey") {
		t.Errorf("legacy WARN = %q", w[1])
	}
	for _, line := range w {
		if strings.Contains(line, sk) || strings.Contains(line, opk) {
			t.Errorf("WARN leaks a key value: %q", line)
		}
	}
}

func TestDiscoverComponents(t *testing.T) {
	cases := []struct {
		name               string
		in                 map[string][]byte
		components, legacy []string
	}{
		{"empty", map[string][]byte{}, nil, nil},
		{"service url only", map[string][]byte{"my-backup-service-url": outputJSON("https://x")}, nil, nil},
		{"marker", map[string][]byte{"my-backup-backup-component": outputJSON("true")}, []string{"my-backup"}, nil},
		{"legacy only", map[string][]byte{"my-backup-signing-key": outputJSON("sk")}, []string{"my-backup"}, []string{"my-backup"}},
		{"operator key alone is not a component", map[string][]byte{"my-backup-operator-key": outputJSON("k")}, nil, nil},
		{"marker and legacy, two components", map[string][]byte{
			"my-backup-backup-component": outputJSON("true"),
			"my-backup-signing-key":      outputJSON("sk"),
			"my-other-backup-component":  outputJSON("true"),
		}, []string{"my-backup", "my-other"}, []string{"my-backup"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, l := discoverComponents(tc.in)
			if !slices.Equal(c, tc.components) || !slices.Equal(l, tc.legacy) {
				t.Errorf("got %v / %v, want %v / %v", c, l, tc.components, tc.legacy)
			}
		})
	}
}
