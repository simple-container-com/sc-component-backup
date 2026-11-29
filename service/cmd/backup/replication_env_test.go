// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestReplicationFromEnv(t *testing.T) {
	t.Run("gcs chosen", func(t *testing.T) {
		rep, err := replicationFromEnv(envOf(map[string]string{"GOEMBEDB_GCS_BUCKET": "state", "K_SERVICE": "bk"}))
		if err != nil || rep == nil {
			t.Fatalf("rep=%v err=%v", rep, err)
		}
		if rep.Backend != "gcs" || rep.GCSBucket != "state" || rep.GCSPrefix != defaultGoEmbedPrefix || rep.S3Bucket != "" {
			t.Fatalf("got %+v", rep)
		}
		if rep.HeartbeatTTL != 90*time.Minute || !rep.AckWaitLiveOnly {
			t.Fatalf("cloud run must get the serverless tuning: %+v", rep)
		}
		if rep.MaxReplicas != 0 {
			t.Fatalf("MaxReplicas default is Lambda-only, got %d", rep.MaxReplicas)
		}
	})
	t.Run("gcs prefix override", func(t *testing.T) {
		rep, _ := replicationFromEnv(envOf(map[string]string{"GOEMBEDB_GCS_BUCKET": "state", "GOEMBEDB_GCS_PREFIX": "p/"}))
		if rep.GCSPrefix != "p/" {
			t.Fatalf("prefix %q", rep.GCSPrefix)
		}
	})
	t.Run("s3 fallback", func(t *testing.T) {
		rep, err := replicationFromEnv(envOf(map[string]string{"GOEMBEDB_S3_BUCKET": "b", "AWS_REGION": "eu-central-1"}))
		if err != nil || rep.Backend != "s3" || rep.S3Bucket != "b" || rep.S3Region != "eu-central-1" || rep.S3Prefix != defaultGoEmbedPrefix {
			t.Fatalf("rep=%+v err=%v", rep, err)
		}
		if rep.AckWaitLiveOnly || rep.HeartbeatTTL != 0 {
			t.Fatalf("long-lived host must keep engine defaults: %+v", rep)
		}
	})
	t.Run("gcs wins over s3", func(t *testing.T) {
		rep, _ := replicationFromEnv(envOf(map[string]string{"GOEMBEDB_GCS_BUCKET": "g", "GOEMBEDB_S3_BUCKET": "s"}))
		if rep.Backend != "gcs" || rep.GCSBucket != "g" || rep.S3Bucket != "" {
			t.Fatalf("got %+v", rep)
		}
	})
	t.Run("cloud run without bucket errors", func(t *testing.T) {
		rep, err := replicationFromEnv(envOf(map[string]string{"K_SERVICE": "bk"}))
		if err == nil || rep != nil {
			t.Fatalf("must refuse: rep=%v err=%v", rep, err)
		}
		if !strings.Contains(err.Error(), "GOEMBEDB_GCS_BUCKET") || !strings.Contains(err.Error(), "Cloud Run") {
			t.Fatalf("error must name the fix: %v", err)
		}
	})
	t.Run("cloud run with only an s3 bucket is accepted", func(t *testing.T) {
		rep, err := replicationFromEnv(envOf(map[string]string{"K_SERVICE": "bk", "GOEMBEDB_S3_BUCKET": "s"}))
		if err != nil || rep.Backend != "s3" {
			t.Fatalf("rep=%+v err=%v", rep, err)
		}
	})
	t.Run("lambda unchanged", func(t *testing.T) {
		rep, err := replicationFromEnv(envOf(map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "f", "GOEMBEDB_S3_BUCKET": "b"}))
		if err != nil || rep.Backend != "s3" || rep.HeartbeatTTL != 90*time.Minute || rep.MaxReplicas != 10 || !rep.AckWaitLiveOnly {
			t.Fatalf("rep=%+v err=%v", rep, err)
		}
		_, err = replicationFromEnv(envOf(map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "f"}))
		if err == nil || !strings.Contains(err.Error(), "GOEMBEDB_S3_BUCKET") {
			t.Fatalf("lambda without bucket must refuse: %v", err)
		}
	})
	t.Run("long-lived host without bucket is single-node", func(t *testing.T) {
		rep, err := replicationFromEnv(envOf(map[string]string{}))
		if err != nil || rep != nil {
			t.Fatalf("rep=%v err=%v", rep, err)
		}
	})
	t.Run("explicit overrides win", func(t *testing.T) {
		rep, _ := replicationFromEnv(envOf(map[string]string{
			"K_SERVICE": "bk", "GOEMBEDB_GCS_BUCKET": "g",
			"GOEMBEDB_HEARTBEAT_TTL": "7m", "GOEMBEDB_MAX_REPLICAS": "24",
		}))
		if rep.HeartbeatTTL != 7*time.Minute || rep.MaxReplicas != 24 {
			t.Fatalf("got %+v", rep)
		}
	})
}

// The boot path, not just the mapping: Cloud Run with no bucket refuses
// before any listener starts.
func TestBootGoEmbedOnce_CloudRunWithoutBucketHardFails(t *testing.T) {
	t.Setenv("GOEMBEDB_SQLITE_DIR", t.TempDir())
	t.Setenv("AWS_LAMBDA_FUNCTION_NAME", "")
	t.Setenv("GOEMBEDB_S3_BUCKET", "")
	t.Setenv("GOEMBEDB_GCS_BUCKET", "")
	t.Setenv("K_SERVICE", "backup")
	_, err := bootGoEmbedOnce(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "GOEMBEDB_GCS_BUCKET") {
		t.Fatalf("want the Cloud Run refusal, got %v", err)
	}
}
