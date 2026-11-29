// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package driver

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Privileges the tenant's Postgres role needs, checked before touching
// data so a missing grant fails with its name instead of a half-written
// archive or a half-applied restore.
//
// Dump (pg_dump --format=custom): USAGE on every non-system schema and
// SELECT on every table and sequence. pg_read_all_data (PG14+) grants
// both; the owning role has them already.
//
// Restore (pg_restore --clean --if-exists --no-owner --no-acl): DROP of
// an existing object requires OWNING it (or membership in its owner
// role); pg_write_all_data is not enough. New objects need CREATE on
// their schema. With --no-owner every restored object ends up owned by
// the restoring role. So the restoring role must own, or be a member of
// the owner of, everything in the target database: in practice the
// application's own role, which is what the plugin registers.

const pgUserRelFilter = ` from pg_class c join pg_namespace n on n.oid = c.relnamespace` +
	` where n.nspname not in ('pg_catalog', 'information_schema')` +
	` and n.nspname !~ '^pg_(toast|temp_|toast_temp_)'`

const pgDumpPrivilegeSQL = `select n.nspname || '.' || c.relname` + pgUserRelFilter +
	` and c.relkind in ('r', 'S')` +
	` and (not has_schema_privilege(n.oid, 'USAGE')` +
	` or (c.relkind = 'S' and not has_sequence_privilege(c.oid, 'SELECT'))` +
	` or (c.relkind = 'r' and not has_table_privilege(c.oid, 'SELECT')))` +
	` order by 1 limit 20`

const pgRestorePrivilegeSQL = `select n.nspname || '.' || c.relname` + pgUserRelFilter +
	` and c.relkind in ('r', 'p', 'S', 'v', 'm', 'f')` +
	` and (not pg_has_role(current_user, c.relowner, 'USAGE')` +
	` or not has_schema_privilege(n.oid, 'CREATE'))` +
	` order by 1 limit 20`

func (p *PostgresDriver) checkDumpPrivileges(ctx context.Context, conn ConnectionSpec) error {
	rows, err := p.psql(ctx, conn, pgDumpPrivilegeSQL, conn.Database, 30*time.Second)
	if err != nil {
		return fmt.Errorf("postgres dump preflight: %w", err)
	}
	if len(rows) > 0 {
		return fmt.Errorf("postgres role %q cannot dump %q: no SELECT/USAGE on %s; grant pg_read_all_data (PG14+) or SELECT on all tables and sequences plus USAGE on their schemas",
			conn.User, conn.Database, strings.Join(rows, ", "))
	}
	return nil
}

func (p *PostgresDriver) checkRestorePrivileges(ctx context.Context, conn ConnectionSpec) error {
	rows, err := p.psql(ctx, conn, pgRestorePrivilegeSQL, conn.Database, 30*time.Second)
	if err != nil {
		return fmt.Errorf("postgres restore preflight: %w", err)
	}
	if len(rows) > 0 {
		return fmt.Errorf("postgres role %q cannot restore into %q: it does not own (or lacks CREATE on the schema of) %s; pg_restore --clean must drop and recreate them, which needs the owning role (pg_write_all_data is not enough)",
			conn.User, conn.Database, strings.Join(rows, ", "))
	}
	return nil
}
