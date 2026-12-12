// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"context"
	"strings"
	"testing"

	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

// gcpPostgresEnv is exactly what sc-plugin-gcp's
// appendUsesPostgresResourceContext emits for a uses: consumer.
func gcpPostgresEnv(resType string) *fakeCollector {
	v := func(n, val string) pApi.ComputeEnvVariable {
		return pApi.ComputeEnvVariable{Name: n, Value: val, ResourceName: "pg", ResourceType: resType, StackName: "infra"}
	}
	return &fakeCollector{
		plain: []pApi.ComputeEnvVariable{
			v("POSTGRES_USERNAME", "app"), v("POSTGRES_DATABASE", "app"),
			v("POSTGRES_HOST", "localhost"), v("POSTGRES_PORT", "5432"),
			v("PGHOST", "localhost"), v("PGUSER", "app"), v("PGDATABASE", "app"),
		},
		secret: []pApi.ComputeEnvVariable{v("POSTGRES_PASSWORD", "s3cret"), v("PGPASSWORD", "s3cret")},
	}
}

func TestDiscover_GCPCloudSQLPostgres(t *testing.T) {
	got := discoverDatabasesFromCollector(gcpPostgresEnv("gcp-cloudsql-postgres"))
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	d := got[0]
	if d.driver != "postgres" || d.user != "app" || d.password != "s3cret" || d.database != "app" || d.cluster != "pg" {
		t.Fatalf("got %+v", d)
	}
}

// POSTGRES_* from anything but sc-plugin-gcp's Cloud SQL resource is not
// discovered: AWS consumers register exactly what they did before.
func TestDiscover_PostgresFromOtherTypesIgnored(t *testing.T) {
	for _, typ := range []string{"aws-rds-postgres", "", "postgres"} {
		if got := discoverDatabasesFromCollector(gcpPostgresEnv(typ)); len(got) != 0 {
			t.Errorf("type %q discovered %+v", typ, got)
		}
	}
}

func TestPostgresTenantResource(t *testing.T) {
	db := discoveredDB{driver: "postgres", user: "app", password: "pw", database: "app", cluster: "pg"}
	inst := map[string]string{"pg": "proj:europe-west1:pg--staging"}

	r, err := postgresTenantResource(db, "svc", inst, true)
	if err != nil {
		t.Fatal(err)
	}
	c := r.Connection
	if c["driver"] != "postgres" || c["instance"] != "proj:europe-west1:pg--staging" || c["user"] != "app" ||
		c["password"] != "pw" || c["database"] != "app" || c["ip_type"] != "private" || c["host"] != "" {
		t.Fatalf("connection %+v", c)
	}
	if r2, _ := postgresTenantResource(db, "svc", inst, false); r2.Connection["ip_type"] != "" {
		t.Fatal("public IP must be the default")
	}

	if _, err := postgresTenantResource(db, "svc", map[string]string{}, false); err == nil || !strings.Contains(err.Error(), "cloudSqlInstances") {
		t.Errorf("unmapped instance: %v", err)
	}
	if _, err := postgresTenantResource(db, "svc", map[string]string{"pg": "localhost"}, false); err == nil {
		t.Error("malformed instance accepted")
	}
	noPw := db
	noPw.password = ""
	if _, err := postgresTenantResource(noPw, "svc", inst, false); err == nil {
		t.Error("missing password accepted")
	}
}

func TestCloudSQLConfigReaders(t *testing.T) {
	raw := map[string]any{
		"cloudSqlInstances": map[string]any{"pg": " p:r:i ", "bad": 3, "empty": ""},
		"cloudSqlPrivateIp": true,
	}
	m := CloudSQLInstancesFromConfig(raw)
	if len(m) != 1 || m["pg"] != "p:r:i" {
		t.Fatalf("got %v", m)
	}
	if !CloudSQLPrivateIPFromConfig(raw) || CloudSQLPrivateIPFromConfig(map[string]any{}) {
		t.Fatal("private ip flag")
	}
}

// Postgres registration needs no peer-invoke (there is no Postgres mint
// capability), so a nil PeerDialer still yields the resource; an
// unmapped instance fails the registration instead of registering a
// tenant that can never be reached.
func TestProvisionScopedUsers_PostgresWithoutPeer(t *testing.T) {
	p := NewProcessor(ProcessorConfig{})
	raw := map[string]any{"cloudSqlInstances": map[string]any{"pg": "proj:europe-west1:pg"}}
	got, err := p.provisionScopedUsers(context.Background(), "svc", gcpPostgresEnv("gcp-cloudsql-postgres"), raw)
	if err != nil || len(got) != 1 || got[0].Connection["instance"] != "proj:europe-west1:pg" {
		t.Fatalf("got %+v err=%v", got, err)
	}
	if _, err := p.provisionScopedUsers(context.Background(), "svc", gcpPostgresEnv("gcp-cloudsql-postgres"), map[string]any{}); err == nil {
		t.Fatal("unmapped instance must fail the registration")
	}
}

func TestPostgresTenantResource_PublishedConnectionName(t *testing.T) {
	col := gcpPostgresEnv("gcp-cloudsql-postgres")
	col.plain = append(col.plain, pApi.ComputeEnvVariable{Name: "POSTGRES_INSTANCE_CONNECTION_NAME", Value: "p:europe-north1:pg--staging", ResourceName: "pg", ResourceType: "gcp-cloudsql-postgres", StackName: "infra"})
	dbs := discoverDatabasesFromCollector(col)
	if len(dbs) != 1 || dbs[0].instance != "p:europe-north1:pg--staging" {
		t.Fatalf("got %+v", dbs)
	}
	r, err := postgresTenantResource(dbs[0], "svc", map[string]string{}, false)
	if err != nil || r.Connection["instance"] != "p:europe-north1:pg--staging" {
		t.Fatalf("published name not used: %v %+v", err, r)
	}
	r, err = postgresTenantResource(dbs[0], "svc", map[string]string{"pg": "o:europe-west1:override"}, false)
	if err != nil || r.Connection["instance"] != "o:europe-west1:override" {
		t.Fatalf("operator map must win: %v %+v", err, r)
	}
	bad := dbs[0]
	bad.instance = "localhost"
	if _, err := postgresTenantResource(bad, "svc", map[string]string{}, false); err == nil {
		t.Fatal("a malformed published name must fail")
	}
}

// k8sPostgresEnv is what api's HelmPostgresOperatorComputeProcessor emits for a
// uses: consumer (compute_proc_postgres.go, appendUsesPostgresResourceContext).
func k8sPostgresEnv() *fakeCollector {
	const typ = "kubernetes-helm-postgres-operator"
	v := func(n, val string) pApi.ComputeEnvVariable {
		return pApi.ComputeEnvVariable{Name: n, Value: val, ResourceName: "pg", ResourceType: typ, StackName: "infra"}
	}
	return &fakeCollector{
		plain: []pApi.ComputeEnvVariable{
			v("POSTGRES_USERNAME", "app"), v("POSTGRES_DATABASE", "app"),
			v("POSTGRES_HOST", "pg--staging.default.svc.cluster.local"), v("POSTGRES_PORT", "5432"),
		},
		secret: []pApi.ComputeEnvVariable{v("POSTGRES_PASSWORD", "s3cret"), v("PGSSLMODE", "require")},
	}
}

func TestDiscover_K8sPostgresOperator(t *testing.T) {
	got := discoverDatabasesFromCollector(k8sPostgresEnv())
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	d := got[0]
	if d.driver != "postgres" || d.host != "pg--staging.default.svc.cluster.local" || d.port != "5432" || d.sslmode != "require" || d.cluster != "pg" {
		t.Fatalf("got %+v", d)
	}
}

func TestProvisionScopedUsers_K8sPostgresHostConnection(t *testing.T) {
	p := NewProcessor(ProcessorConfig{})
	// No cloudSqlInstances: a host-reachable database needs no connection name.
	got, err := p.provisionScopedUsers(context.Background(), "svc", k8sPostgresEnv(), map[string]any{})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v err=%v", got, err)
	}
	c := got[0].Connection
	if c["host"] != "pg--staging.default.svc.cluster.local" || c["port"] != "5432" || c["user"] != "app" ||
		c["password"] != "s3cret" || c["database"] != "app" || c["sslmode"] != "require" || c["instance"] != "" {
		t.Fatalf("connection %+v", c)
	}
}

// On a preview the password is an unresolved Pulumi output, so the env is
// absent entirely and nothing is discovered rather than registering a tenant
// with an empty credential.
func TestDiscover_K8sPostgresOperatorWithoutPasswordRegistersNothing(t *testing.T) {
	col := k8sPostgresEnv()
	col.secret = nil
	p := NewProcessor(ProcessorConfig{})
	got, err := p.provisionScopedUsers(context.Background(), "svc", col, map[string]any{})
	if err == nil && len(got) != 0 {
		t.Fatalf("registered %+v", got)
	}
}
