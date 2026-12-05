// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"context"
	"net"
	"net/http"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

const masterKey = "a-master-signing-key-that-is-not-the-project-key"

type fakeCore struct {
	scpluginv1.UnimplementedSCCoreServer
	secrets map[string]string
	refs    []string
}

func (f *fakeCore) ResolveSecret(_ context.Context, req *scpluginv1.ResolveSecretRequest) (*scpluginv1.ResolveSecretResponse, error) {
	f.refs = append(f.refs, req.GetSecretRef())
	v, ok := f.secrets[req.GetSecretRef()]
	if !ok {
		return nil, status.Error(codes.NotFound, "no such secret")
	}
	return &scpluginv1.ResolveSecretResponse{Value: v}, nil
}

func startCore(t *testing.T, impl scpluginv1.SCCoreServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	scpluginv1.RegisterSCCoreServer(s, impl)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return lis.Addr().String()
}

func deregWithCore(t *testing.T, addr string) []deregCall {
	t.Helper()
	srv, calls := deregServer(t, http.StatusOK, 0)
	req := destroyReq(false, usedResource("my-comp", srv.URL, map[string]any{"signingKey": masterKey}))
	req.Header.SccoreAddress = addr
	if err := preDestroy(t.Context(), scPlugin.NewPublisher(0), req); err != nil {
		t.Fatal(err)
	}
	return calls()
}

func TestTenantSigningKey_UsesProjectKeyWhenCoreHasIt(t *testing.T) {
	core := &fakeCore{secrets: map[string]string{"my-comp-project-key--app": deregKey}}
	got := deregWithCore(t, startCore(t, core))
	if len(got) != 1 {
		t.Fatalf("calls = %+v, want one DELETE verified with the project key", got)
	}
	if len(core.refs) != 1 || core.refs[0] != "my-comp-project-key--app" {
		t.Errorf("resolved refs = %v, want [my-comp-project-key--app]", core.refs)
	}
}

func TestTenantSigningKey_FallsBackToSigningKey(t *testing.T) {
	for name, impl := range map[string]scpluginv1.SCCoreServer{
		"not found":     &fakeCore{secrets: map[string]string{}},
		"older core":    scpluginv1.UnimplementedSCCoreServer{},
		"other project": &fakeCore{secrets: map[string]string{"my-comp-project-key--other": deregKey}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := deregWithCore(t, startCore(t, impl)); len(got) != 0 {
				t.Errorf("a token the server verified with the project key was minted without it: %+v", got)
			}
		})
	}
}
