// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"encoding/json"
	"reflect"
	"testing"

	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

// SC core walks uses: in map order. When the backup runs before scc-pg,
// scc-pg (and any component after it) is reported pending; self and
// entries that already emitted env are not.
func TestPendingUses(t *testing.T) {
	c := &fakeCollector{plain: []pApi.ComputeEnvVariable{{Name: "SC_NOTIFY_URL", ResourceName: "scc-notifier"}}}
	got := pendingUses([]string{"scc-pg", "scc-notifier", "scc-backup", "scc-observatory"}, "scc-backup", c)
	if want := []string{"scc-observatory", "scc-pg"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pending = %v, want %v", got, want)
	}
	pg := gcpPostgresEnv("gcp-cloudsql-postgres")
	pg.plain = append(pg.plain, pApi.ComputeEnvVariable{Name: "SC_NOTIFY_URL", ResourceName: "scc-notifier"})
	for i := range pg.plain {
		pg.plain[i].ResourceName = map[bool]string{true: "scc-notifier", false: "scc-pg"}[pg.plain[i].Name == "SC_NOTIFY_URL"]
	}
	if got := pendingUses([]string{"scc-pg", "scc-notifier", "scc-backup"}, "scc-backup", pg); len(got) != 0 {
		t.Fatalf("everything ran first, pending = %v", got)
	}
}

func TestUsesFromClientDescriptor(t *testing.T) {
	// The shape core actually sends (json.Marshal of api.StackClientDescriptor).
	var wire map[string]any
	if err := json.Unmarshal([]byte(`{"type":"cloud-compose","parent":"scc-infra/scc","parentEnv":"staging","template":"gke-autopilot","Config":{"config":{"runs":["web"],"uses":["scc-pg","scc-backup"]}}}`), &wire); err != nil {
		t.Fatal(err)
	}
	if got := UsesFromClientDescriptor(wire); !reflect.DeepEqual(got, []string{"scc-pg", "scc-backup"}) {
		t.Fatalf("wire shape: got %v", got)
	}
	raw := map[string]any{"type": "cloud-compose", "config": map[string]any{"uses": []any{"scc-pg", "scc-backup"}}}
	if got := UsesFromClientDescriptor(raw); !reflect.DeepEqual(got, []string{"scc-pg", "scc-backup"}) {
		t.Fatalf("got %v", got)
	}
	if got := UsesFromClientDescriptor(nil); got != nil {
		t.Fatalf("nil descriptor: %v", got)
	}
}

// The collector keeps the first value per name. A POSTGRES_DATABASE from
// another resource must not be paired with the Cloud SQL credentials.
func TestDiscover_PostgresPartsFromDifferentResourcesRejected(t *testing.T) {
	c := gcpPostgresEnv("gcp-cloudsql-postgres")
	for i := range c.plain {
		if c.plain[i].Name == "POSTGRES_DATABASE" {
			c.plain[i].ResourceName = "other-db"
		}
	}
	for _, d := range discoverDatabasesFromCollector(c) {
		if d.driver == "postgres" {
			t.Fatalf("mixed-resource postgres env discovered: %+v", d)
		}
	}
}
