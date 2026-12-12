// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"regexp"
	"strings"

	"github.com/pkg/errors"
)

// CloudSQLInstancesFromConfig reads the component's `cloudSqlInstances`
// map: SC resource name of a gcp-cloudsql-postgres -> Cloud SQL
// connection name ("project:region:instance"). sc-plugin-gcp publishes
// neither the connection name nor a reachable host to consumers (the
// host it emits is the consumer pod's own proxy sidecar), so the operator
// names it once on the backup component.
func CloudSQLInstancesFromConfig(raw map[string]any) map[string]string {
	out := map[string]string{}
	m, _ := raw["cloudSqlInstances"].(map[string]any)
	for k, v := range m {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out[k] = strings.TrimSpace(s)
		}
	}
	return out
}

var cloudSQLInstanceRe = regexp.MustCompile(`^[a-z0-9.:-]+:[a-z0-9-]+:[a-z0-9-]+$`)

// postgresTenantResource builds the tenant row for a discovered Cloud SQL
// Postgres database. No scoped user is minted: sc-plugin-gcp has no
// mint-scoped-user capability for Postgres, and a read-only role could
// dump but never restore (pg_restore --clean must DROP objects, which
// only their owner may do). The consumer's own role owns its objects, so
// it is the credential that makes both directions work. The service's
// driver re-checks the grants before every dump and restore.
//
// Fails (and so blocks the consumer deploy, like every other backup
// registration failure) when the instance is unknown or malformed, or
// the credential is incomplete: registering a tenant that can never be
// reached would only show up later as a failed backup.
func postgresTenantResource(db discoveredDB, consumerStack string, instances map[string]string, privateIP bool) (TenantResource, error) {
	if db.host != "" {
		return postgresHostTenantResource(db, consumerStack)
	}
	inst, ok := instances[db.cluster]
	if !ok && db.instance != "" {
		inst, ok = db.instance, true
	}
	if !ok {
		return TenantResource{}, errors.Errorf("postgres %q used by %q: add `cloudSqlInstances: {%s: <project:region:instance>}` to the backup component config (this sc-plugin-gcp publishes no POSTGRES_INSTANCE_CONNECTION_NAME)", db.cluster, consumerStack, db.cluster)
	}
	if !cloudSQLInstanceRe.MatchString(inst) {
		return TenantResource{}, errors.Errorf("cloudSqlInstances.%s=%q is not a project:region:instance connection name", db.cluster, inst)
	}
	if db.user == "" || db.password == "" || db.database == "" {
		return TenantResource{}, errors.Errorf("postgres %q used by %q: POSTGRES_USERNAME/POSTGRES_PASSWORD/POSTGRES_DATABASE incomplete in the consumer env", db.cluster, consumerStack)
	}
	conn := map[string]string{
		"driver":   "postgres",
		"instance": inst,
		"user":     db.user,
		"password": db.password,
		"database": db.database,
		"cluster":  db.cluster,
	}
	if privateIP {
		conn["ip_type"] = "private"
	}
	return TenantResource{Type: "postgres", Name: consumerStack, Connection: conn}, nil
}

// CloudSQLPrivateIPFromConfig reads `cloudSqlPrivateIp: true`: dial the
// instances' private IP (needs Direct VPC egress on the backup service).
func CloudSQLPrivateIPFromConfig(raw map[string]any) bool {
	v, _ := raw["cloudSqlPrivateIp"].(bool)
	return v
}

// postgresHostTenantResource is the tenant row for a Postgres the backup service
// reaches by host and port (the Zalando operator's in-cluster Service), as
// opposed to a Cloud SQL instance reached through the connector. Same credential
// choice as the Cloud SQL variant: the consumer's own role, which owns its
// objects and so can both dump and `pg_restore --clean`.
func postgresHostTenantResource(db discoveredDB, consumerStack string) (TenantResource, error) {
	if db.user == "" || db.password == "" || db.database == "" {
		return TenantResource{}, errors.Errorf("postgres %q used by %q: POSTGRES_USERNAME/POSTGRES_PASSWORD/POSTGRES_DATABASE incomplete in the consumer env", db.cluster, consumerStack)
	}
	port := db.port
	if port == "" {
		port = "5432"
	}
	conn := map[string]string{
		"driver":   "postgres",
		"host":     db.host,
		"port":     port,
		"user":     db.user,
		"password": db.password,
		"database": db.database,
		"cluster":  db.cluster,
	}
	if db.sslmode != "" {
		conn["sslmode"] = db.sslmode
	}
	return TenantResource{Type: "postgres", Name: consumerStack, Connection: conn}, nil
}
