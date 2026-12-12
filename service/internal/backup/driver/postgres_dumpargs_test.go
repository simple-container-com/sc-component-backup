// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package driver

import (
	"slices"
	"testing"
)

// A dump that carries the operator-owned schemas cannot be restored by an
// app-scoped role (`pg_restore --clean` fails with "permission denied for
// schema metric_helpers"), so the dump must leave them out.
func TestPgDumpArgsExcludeOperatorSchemas(t *testing.T) {
	args := pgDumpArgs("host=h dbname=d")
	for _, schema := range []string{"metric_helpers", "user_management"} {
		if !slices.Contains(args, "--exclude-schema="+schema) {
			t.Errorf("pg_dump args %v do not exclude schema %q", args, schema)
		}
	}
	for _, ext := range []string{"set_user", "pg_stat_statements", "pg_stat_kcache"} {
		if !slices.Contains(args, "--exclude-extension="+ext) {
			t.Errorf("pg_dump args %v do not exclude extension %q", args, ext)
		}
	}
	if !slices.Contains(args, "--dbname=host=h dbname=d") {
		t.Errorf("pg_dump args %v lost the --dbname conninfo", args)
	}
}
