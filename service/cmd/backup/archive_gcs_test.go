// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup/storage"
)

// fakeGCS answers the bucket probe NewGCSStore makes and, as the
// metadata server, the attached service account's email (the Cloud Run
// ADC path). No credentials are configured anywhere: STORAGE_TYPE=gcs
// must work on ADC alone.
func fakeGCS(t *testing.T, bucket string) (string, *atomic.Int32) {
	t.Helper()
	var probes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/storage/v1/b/"+bucket:
			// Object-level roles only, as on Cloud Run: no storage.buckets.get.
			http.Error(w, `{"error":{"code":403,"message":"storage.buckets.get denied"}}`, http.StatusForbidden)
		case r.URL.Path == "/storage/v1/b/"+bucket+"/o":
			probes.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"kind":"storage#objects"}`))
		case strings.HasPrefix(r.URL.Path, "/storage/v1/b/"):
			http.Error(w, `{"error":{"code":404,"message":"Not Found"}}`, http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/service-accounts/default/email"):
			w.Header().Set("Metadata-Flavor", "Google")
			_, _ = w.Write([]byte("sc-abc@proj.iam.gserviceaccount.com"))
		default:
			w.Header().Set("Metadata-Flavor", "Google")
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), &probes
}

func TestBuildArchiveStore_GCSSelectedOnADC(t *testing.T) {
	host, probes := fakeGCS(t, "bk-archive--staging")
	t.Setenv("STORAGE_EMULATOR_HOST", host)
	t.Setenv("GCE_METADATA_HOST", host)
	t.Setenv("STORAGE_TYPE", "gcs")
	t.Setenv("STORAGE_BUCKET", "bk-archive--staging")
	t.Setenv("STORAGE_CREDENTIALS_FILE", "")

	st, loc, err := buildArchiveStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.(*storage.GCSStore); !ok {
		t.Fatalf("STORAGE_TYPE=gcs built %T", st)
	}
	if loc != "gs://bk-archive--staging/" {
		t.Fatalf("location %q", loc)
	}
	if probes.Load() != 1 {
		t.Fatalf("bucket probe count %d", probes.Load())
	}
}

func TestBuildArchiveStore_GCSMissingBucketFails(t *testing.T) {
	host, _ := fakeGCS(t, "exists")
	t.Setenv("STORAGE_EMULATOR_HOST", host)
	t.Setenv("GCE_METADATA_HOST", host)
	t.Setenv("STORAGE_TYPE", "gcs")

	t.Setenv("STORAGE_BUCKET", "")
	if _, _, err := buildArchiveStore(context.Background()); err == nil || !strings.Contains(err.Error(), "STORAGE_BUCKET") {
		t.Fatalf("empty bucket: %v", err)
	}
	t.Setenv("STORAGE_BUCKET", "does-not-exist")
	if _, _, err := buildArchiveStore(context.Background()); err == nil || !strings.Contains(err.Error(), "does-not-exist") {
		t.Fatalf("absent bucket must fail at boot: %v", err)
	}
}
