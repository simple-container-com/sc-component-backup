// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"strings"
	"testing"
)

func TestStorageKindAndRestoreHint(t *testing.T) {
	for loc, want := range map[string]string{"gs://b/p": "gcs", "s3://b/p": "s3", "": "s3", "/var/lib/backups": "filesystem"} {
		if got := StorageKind(loc); got != want {
			t.Errorf("StorageKind(%q) = %q, want %q", loc, got, want)
		}
	}
	gcs := restoreHintFor("gcs", "postgres", "app").Command
	if !strings.HasPrefix(gcs, "gcloud storage cat gs://<bucket>/{key} | gunzip | pg_restore") || strings.Contains(gcs, "aws s3") {
		t.Fatalf("gcs hint: %q", gcs)
	}
	if s3 := restoreHint("postgres", "app").Command; !strings.HasPrefix(s3, "aws s3 cp s3://") {
		t.Fatalf("s3 hint changed: %q", s3)
	}
}
