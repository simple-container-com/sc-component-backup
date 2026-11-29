// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package driver

import (
	"context"
	"os"
	"strings"
	"testing"
)

// Test() on a Cloud SQL tenant opens one tunnel for both probes and gives
// no sslmode advice: TLS is the connector's job, libpq only sees loopback.
func TestPostgresTest_CloudSQLOneTunnelNoSSLWarning(t *testing.T) {
	fake := &fakeCloudSQL{upstream: echoServer(t)}
	tunnels := 0
	prev := cloudSQLDialerFactory
	cloudSQLDialerFactory = func(context.Context) (CloudSQLDialer, error) { tunnels++; return fake, nil }
	t.Cleanup(func() { cloudSQLDialerFactory = prev })
	bin := t.TempDir()
	psqlArgs := fakePgBin(t, bin, "psql", "15.4\n", 0)
	fakePgBin(t, bin, "pg_dump", "pg_dump (PostgreSQL) 15.8\n", 0)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	conn := cloudSQLConn()
	conn.URI = "postgresql://app@10.1.2.3:5432/app"
	res, err := (&PostgresDriver{}).Test(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	if tunnels != 1 {
		t.Fatalf("opened %d Cloud SQL tunnels, want 1", tunnels)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "sslmode") {
			t.Fatalf("false sslmode warning on Cloud SQL: %v", res.Warnings)
		}
	}
	if !strings.Contains(readArgs(t, psqlArgs), "host='127.0.0.1'") {
		t.Fatalf("psql must go through the tunnel: %q", readArgs(t, psqlArgs))
	}
	if res.ServerVersion != "15.4" {
		t.Fatalf("server version %q (%+v)", res.ServerVersion, res)
	}
}
