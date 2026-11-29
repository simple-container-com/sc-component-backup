// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package driver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

type fakeClosable struct {
	closed bool
}

func (f *fakeClosable) Dial(context.Context, string, bool) (net.Conn, error) {
	return nil, errors.New("unused")
}
func (f *fakeClosable) Close() error { f.closed = true; return nil }

// A failed first init (metadata server not ready on a cold start) must not
// disable Cloud SQL for the life of the container.
func TestDefaultCloudSQLDialer_RetriesAfterInitFailure(t *testing.T) {
	prev := newConnector
	t.Cleanup(func() { newConnector = prev; _ = CloseCloudSQLDialer() })
	_ = CloseCloudSQLDialer()
	calls := 0
	ok := &fakeClosable{}
	newConnector = func(context.Context) (closableDialer, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("metadata: connection refused")
		}
		return ok, nil
	}
	if _, err := defaultCloudSQLDialer(t.Context()); err == nil {
		t.Fatal("first init should fail")
	}
	d, err := defaultCloudSQLDialer(t.Context())
	if err != nil || d != ok {
		t.Fatalf("second init: d=%v err=%v (a failure must not be cached)", d, err)
	}
	if again, _ := defaultCloudSQLDialer(t.Context()); again != ok || calls != 2 {
		t.Fatalf("a working connector must be reused (calls=%d)", calls)
	}
	if err := CloseCloudSQLDialer(); err != nil || !ok.closed {
		t.Fatalf("close: err=%v closed=%v", err, ok.closed)
	}
}

// The connector's dial error (IAM 403, private IP timeout) is logged, since
// pg_dump only sees a closed socket.
func TestCloudSQLTunnel_DialErrorIsLogged(t *testing.T) {
	var buf bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLog) })
	useFakeCloudSQL(t, &fakeCloudSQL{err: errors.New("googleapi: Error 403: cloudsql.instances.connect denied")})

	tun, err := openCloudSQLTunnel(t.Context(), "p:europe-north1:db", false)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", tun.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.ReadAll(c)
	_ = c.Close()
	_ = tun.Close()
	if !strings.Contains(buf.String(), "cloudsql.instances.connect denied") {
		t.Fatalf("dial error not logged: %q", buf.String())
	}
}
