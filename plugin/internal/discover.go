// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

// Slice 1d.7: auto-discover databases from the consumer's sibling
// compute processors. Operator feedback 2026-11-14:
//
//   "we WANT to have this dynamically defined by every service deployed.
//    Every service must 'register' its database in the backup component
//    dynamically, without any explicit config needed."
//
// The sc-plugin-mongodb ComputeProcessor already emits `MONGO_URI` +
// `MONGO_DATABASE` (+ MONGO_USER + MONGO_PASSWORD) into the consumer's
// env via `collector.AddEnvVariableIfNotExist` / AddSecretEnvVariableIfNotExist.
// When the backup plugin's ComputeProcess fires on the SAME consumer
// deploy, those entries are already in the collector's accumulated
// state — the backup plugin reads them to discover what DBs the
// consumer actually uses.
//
// Replaces the operator-authored `databases: [{resource: ..., driver:
// ..., cluster: ...}]` block from slice 1d.1/1d.3/1d.4. That block is
// now unnecessary surface; operators' server.yaml drops it entirely.

// discoveredDB is one database the consumer deploys into. The URI +
// Database values are the PRE-ARN-substitution ones the collector
// holds at compute-process time (service's ARN resolver only matters
// at Lambda startup; here we have the real string).
type discoveredDB struct {
	driver   string
	uri      string // mongodb+srv://user:pass@host/?...
	database string
	user     string // prior sibling's compute-processor-minted user (not the scoped one)
	// cluster is the SC resource name of the mongodb/postgres/mysql
	// sibling (e.g. "the-mongo", "forge-infra-mongo"). Read from the
	// collector's ComputeEnvVariable.ResourceName field — the mongodb
	// plugin stamps it on every MONGO_* env var it emits. Used by the
	// Tier-4 peer-invoke path to route scoped-user mint calls to the
	// right mongodb cluster (sc-plugin-mongodb's peer handlers look up
	// Atlas creds by cluster name).
	cluster string

	// Postgres only: the consumer's own role (POSTGRES_USERNAME /
	// POSTGRES_PASSWORD from sc-plugin-gcp). It owns the application's
	// objects, which is what pg_restore --clean needs.
	password string
	// instance is POSTGRES_INSTANCE_CONNECTION_NAME when sc-plugin-gcp
	// publishes it (project:region:instance).
	instance string

	// Postgres on Kubernetes (the Zalando operator): the in-cluster Service
	// the consumer's POSTGRES_HOST/PORT point at, and the sslmode it requires.
	// The backup service runs in the same cluster, so it dials the Service
	// directly instead of going through a Cloud SQL connector.
	host    string
	port    string
	sslmode string
}

// gcpCloudSQLPostgresType is the resource type sc-plugin-gcp stamps on
// the POSTGRES_* env it emits for a `uses: [<gcp-cloudsql-postgres>]`
// consumer. Discovery keys on it so an AWS consumer's env (or anything
// else that happens to set POSTGRES_*) is never picked up.
const gcpCloudSQLPostgresType = "gcp-cloudsql-postgres"

// k8sPostgresOperatorType is the resource type SC core stamps on the
// POSTGRES_* env its Zalando postgres-operator compute processor emits
// (kubernetes.HelmPostgresOperatorComputeProcessor). Unlike Cloud SQL the host
// is a reachable in-cluster Service, so no connection name is needed.
const k8sPostgresOperatorType = "kubernetes-helm-postgres-operator"

// discoverDatabasesFromCollector walks the consumer's accumulated env
// vars (both plain + secret) and returns one `discoveredDB` per
// database the consumer uses.
//
// Today: only mongodb (`MONGO_URI` + `MONGO_DATABASE` + optional
// `MONGO_USER`). Postgres/MySQL entries land when sc-plugin-aws'
// RDS compute processors emit their own canonical `POSTGRES_URI` /
// `MYSQL_URI` env.
//
// **Ordering caveat**: this only sees env vars emitted by sibling
// compute processors that ran BEFORE the backup plugin's. SC core
// processes `uses:` in the operator's declaration order, so
// `uses: [the-mongo, my-backup]` works and `uses: [my-backup,
// the-mongo]` discovers nothing. Documented in the backup
// component's README; will go away if SC core starts sorting
// Component-type processors last (api follow-up).
func discoverDatabasesFromCollector(collector pApi.ComputeContextCollector) []discoveredDB {
	// Build name→value AND name→resourceName maps from both plain +
	// secret env lists. The collector's AddEnv* methods enforce
	// no-overwrite, so each name has at most one value here. We keep a
	// parallel resourceName map so the Tier-4 peer-invoke mint path can
	// identify the mongodb cluster by SC resource name (the mongodb
	// plugin stamps ResourceName on every MONGO_* it emits; see
	// sc-plugin-mongodb/plugin/internal/compute_proc.go).
	byName := make(map[string]string, 16)
	byResource := make(map[string]string, 16)
	byType := make(map[string]string, 16)
	for _, e := range collector.EnvVariables() {
		byName[e.Name] = e.Value
		byResource[e.Name] = e.ResourceName
		byType[e.Name] = e.ResourceType
	}
	for _, e := range collector.SecretEnvVariables() {
		byName[e.Name] = e.Value
		byResource[e.Name] = e.ResourceName
		byType[e.Name] = e.ResourceType
	}

	var out []discoveredDB
	if uri := byName["MONGO_URI"]; uri != "" {
		out = append(out, discoveredDB{
			driver:   "mongodb",
			uri:      uri,
			database: byName["MONGO_DATABASE"],
			user:     byName["MONGO_USER"],
			cluster:  byResource["MONGO_URI"],
		})
	}
	// sc-plugin-gcp's gcp-cloudsql-postgres (postgres_compute_proc.go,
	// appendUsesPostgresResourceContext): POSTGRES_USERNAME,
	// POSTGRES_DATABASE, POSTGRES_HOST=localhost, POSTGRES_PORT=5432 and
	// secret POSTGRES_PASSWORD. The host is the consumer pod's proxy
	// sidecar, useless to the backup service, so the instance is
	// resolved separately (cloudSqlInstances).
	// All parts must come from one resource: the collector keeps the first
	// value per name, so another plugin's POSTGRES_DATABASE could otherwise
	// be paired with this one's credentials.
	pgRes := byResource["POSTGRES_USERNAME"]
	pgConsistent := byResource["POSTGRES_PASSWORD"] == pgRes && byResource["POSTGRES_DATABASE"] == pgRes &&
		(byName["POSTGRES_INSTANCE_CONNECTION_NAME"] == "" || byResource["POSTGRES_INSTANCE_CONNECTION_NAME"] == pgRes)
	if byType["POSTGRES_USERNAME"] == gcpCloudSQLPostgresType && byName["POSTGRES_USERNAME"] != "" && pgConsistent {
		out = append(out, discoveredDB{
			driver:   "postgres",
			database: byName["POSTGRES_DATABASE"],
			user:     byName["POSTGRES_USERNAME"],
			password: byName["POSTGRES_PASSWORD"],
			cluster:  byResource["POSTGRES_USERNAME"],
			instance: byName["POSTGRES_INSTANCE_CONNECTION_NAME"],
		})
	}
	// SC core's kubernetes-helm-postgres-operator: POSTGRES_USERNAME/DATABASE/
	// HOST/PORT, secret POSTGRES_PASSWORD and PGSSLMODE. Same single-resource
	// rule as above. The password is a Pulumi output, so on a preview it is empty
	// and the database is skipped until the real apply.
	if byType["POSTGRES_USERNAME"] == k8sPostgresOperatorType && byName["POSTGRES_USERNAME"] != "" &&
		byName["POSTGRES_HOST"] != "" && byResource["POSTGRES_HOST"] == pgRes && pgConsistent {
		out = append(out, discoveredDB{
			driver:   "postgres",
			database: byName["POSTGRES_DATABASE"],
			user:     byName["POSTGRES_USERNAME"],
			password: byName["POSTGRES_PASSWORD"],
			cluster:  pgRes,
			host:     byName["POSTGRES_HOST"],
			port:     byName["POSTGRES_PORT"],
			sslmode:  byName["PGSSLMODE"],
		})
	}
	// MySQL: follow-up when a database plugin emits it.
	return out
}
