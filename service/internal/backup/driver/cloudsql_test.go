// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package driver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeCloudSQL stands in for the connector: Dial reaches a local server
// and records what was asked for.
type fakeCloudSQL struct {
	upstream  string
	err       error
	instances []string
	private   []bool
}

func (f *fakeCloudSQL) Dial(_ context.Context, instance string, privateIP bool) (net.Conn, error) {
	f.instances = append(f.instances, instance)
	f.private = append(f.private, privateIP)
	if f.err != nil {
		return nil, f.err
	}
	return net.Dial("tcp", f.upstream)
}

func useFakeCloudSQL(t *testing.T, f *fakeCloudSQL) {
	t.Helper()
	prev := cloudSQLDialerFactory
	cloudSQLDialerFactory = func(context.Context) (CloudSQLDialer, error) { return f, nil }
	t.Cleanup(func() { cloudSQLDialerFactory = prev })
}

// echoServer upper-cases what it reads, so a passing test proves bytes
// made the round trip through the far end rather than an echo in place.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b, _ := io.ReadAll(c)
				_, _ = c.Write(bytes.ToUpper(b))
			}()
		}
	}()
	return ln.Addr().String()
}

func TestCloudSQLTunnel_ForwardsThroughDialer(t *testing.T) {
	f := &fakeCloudSQL{upstream: echoServer(t)}
	useFakeCloudSQL(t, f)
	tun, err := openCloudSQLTunnel(context.Background(), "proj:europe-west1:pg", true)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	c, err := net.Dial("tcp", tun.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = c.Write([]byte("select 1"))
	_ = c.(*net.TCPConn).CloseWrite()
	got, _ := io.ReadAll(c)
	if string(got) != "SELECT 1" {
		t.Fatalf("tunnel returned %q", got)
	}
	if len(f.instances) != 1 || f.instances[0] != "proj:europe-west1:pg" || !f.private[0] {
		t.Fatalf("dialer saw %v %v", f.instances, f.private)
	}
	if !strings.HasPrefix(tun.ln.Addr().String(), "127.0.0.1:") {
		t.Fatalf("tunnel must bind loopback only, got %s", tun.ln.Addr())
	}
}

func TestCloudSQLTunnel_DialFailureClosesClient(t *testing.T) {
	useFakeCloudSQL(t, &fakeCloudSQL{err: errors.New("403 cloudsql.instances.connect denied")})
	tun, err := openCloudSQLTunnel(context.Background(), "proj:europe-west1:pg", false)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	c, err := net.Dial("tcp", tun.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
		t.Fatalf("want a clean close with no data, got %q err=%v", b, err)
	}
}

func TestCloudSQLTunnel_RejectsBadInstanceName(t *testing.T) {
	useFakeCloudSQL(t, &fakeCloudSQL{})
	for _, bad := range []string{"", "pg", "proj/pg", "proj:pg", "Proj:Region:PG", "proj:r:pg;rm -rf"} {
		if _, err := openCloudSQLTunnel(context.Background(), bad, false); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, good := range []string{"proj:europe-west1:pg--staging", "example.com:proj:us-central1:db"} {
		if !ValidCloudSQLInstance(good) {
			t.Errorf("rejected %q", good)
		}
	}
}

// fakePgBin writes a fake CLI that records its argv and prints out.
func fakePgBin(t *testing.T, dir, name, out string, exit int) string {
	t.Helper()
	argsFile := filepath.Join(dir, name+".args")
	outFile := filepath.Join(dir, name+".out")
	if err := os.WriteFile(outFile, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + argsFile + "\ncat " + outFile + "\nexit " + string(rune('0'+exit)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return argsFile
}

func readArgs(t *testing.T, path string) string {
	t.Helper()
	b, _ := os.ReadFile(path)
	return string(b)
}

func cloudSQLConn() ConnectionSpec {
	return ConnectionSpec{
		User: "app", Password: "pw", Database: "app",
		CloudSQLInstance: "proj:europe-west1:pg",
		URI:              "postgresql://app@localhost:5432/app?sslmode=require",
	}
}

func TestPostgresDump_CloudSQLGoesThroughTunnel(t *testing.T) {
	useFakeCloudSQL(t, &fakeCloudSQL{upstream: echoServer(t)})
	bin := t.TempDir()
	psqlArgs := fakePgBin(t, bin, "psql", "", 0)
	dumpArgs := fakePgBin(t, bin, "pg_dump", "ARCHIVE", 0)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	var out bytes.Buffer
	if err := (&PostgresDriver{}).Dump(context.Background(), cloudSQLConn(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ARCHIVE") {
		t.Fatalf("dump output %q", out.String())
	}
	got := readArgs(t, dumpArgs)
	if !strings.Contains(got, "host='127.0.0.1'") || strings.Contains(got, "localhost") || !strings.Contains(got, "sslmode='disable'") {
		t.Fatalf("pg_dump must target the loopback tunnel with sslmode=disable, got %q", got)
	}
	if !strings.Contains(readArgs(t, psqlArgs), "has_table_privilege") {
		t.Fatal("dump preflight did not run")
	}
}

func TestPostgresDump_CloudSQLPreflightBlocksMissingGrants(t *testing.T) {
	useFakeCloudSQL(t, &fakeCloudSQL{upstream: echoServer(t)})
	bin := t.TempDir()
	fakePgBin(t, bin, "psql", "public.payments\naudit.log\n", 0)
	dumpArgs := fakePgBin(t, bin, "pg_dump", "ARCHIVE", 0)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := (&PostgresDriver{}).Dump(context.Background(), cloudSQLConn(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "public.payments") || !strings.Contains(err.Error(), "pg_read_all_data") {
		t.Fatalf("want a named-grant error, got %v", err)
	}
	if readArgs(t, dumpArgs) != "" {
		t.Fatal("pg_dump ran despite the failed preflight")
	}
}

func TestPostgresRestore_CloudSQLPreflightRequiresOwnership(t *testing.T) {
	useFakeCloudSQL(t, &fakeCloudSQL{upstream: echoServer(t)})
	bin := t.TempDir()
	fakePgBin(t, bin, "psql", "public.users\n", 0)
	restoreArgs := fakePgBin(t, bin, "pg_restore", "", 0)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := (&PostgresDriver{}).Restore(context.Background(), cloudSQLConn(), strings.NewReader("x"))
	if err == nil || !strings.Contains(err.Error(), "public.users") || !strings.Contains(err.Error(), "owning role") {
		t.Fatalf("want an ownership error, got %v", err)
	}
	if readArgs(t, restoreArgs) != "" {
		t.Fatal("pg_restore ran despite the failed preflight")
	}
}

func TestPostgresRestore_CloudSQLOwnerRestores(t *testing.T) {
	useFakeCloudSQL(t, &fakeCloudSQL{upstream: echoServer(t)})
	bin := t.TempDir()
	psqlArgs := fakePgBin(t, bin, "psql", "", 0)
	restoreArgs := fakePgBin(t, bin, "pg_restore", "", 0)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := (&PostgresDriver{}).Restore(context.Background(), cloudSQLConn(), strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	got := readArgs(t, restoreArgs)
	for _, want := range []string{"--clean", "--no-owner", "host='127.0.0.1'"} {
		if !strings.Contains(got, want) {
			t.Errorf("pg_restore args missing %q: %q", want, got)
		}
	}
	if !strings.Contains(readArgs(t, psqlArgs), "pg_has_role") {
		t.Fatal("restore preflight did not run")
	}
}

// A non-Cloud-SQL conn (the AWS path) keeps its host and runs no
// preflight: behaviour there is unchanged.
func TestPostgresDump_PlainHostUnchanged(t *testing.T) {
	bin := t.TempDir()
	psqlArgs := fakePgBin(t, bin, "psql", "public.x\n", 0)
	dumpArgs := fakePgBin(t, bin, "pg_dump", "A", 0)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := (&PostgresDriver{}).Dump(context.Background(), ConnectionSpec{Host: "db.internal", User: "u", Password: "p", Database: "d"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readArgs(t, dumpArgs), "host='db.internal'") || readArgs(t, psqlArgs) != "" {
		t.Fatalf("plain path changed: dump=%q psql=%q", readArgs(t, dumpArgs), readArgs(t, psqlArgs))
	}
}
