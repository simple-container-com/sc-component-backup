// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// go-embedb boot helper for sc-component-backup. Kept in its own file
// so the existing metadata-store selection path (the default,
// external Mongo / Postgres / MySQL / SQLite / colocated) stays
// readable without the ferretdb / embedded-listener machinery
// showing in main.go or config.go.
//
// Pattern mirrors forge-notifier/cmd/notifier/boot_goembedb.go, which
// in turn mirrors sc-component-observatory/service/cmd/observatory/
// boot_goembedb.go and go-embedb's own cmd/smoke-lambda/main.go
// bootEmbed(): one cold-start boot, a package-scoped FerretDB
// instance plus a connected `*mongo.Client`, every subsequent handler
// call reuses both. The Lambda-correctness knobs (AckWaitLiveOnly,
// large HeartbeatTTL, auto replicaId from AWS_LAMBDA_LOG_STREAM_NAME)
// are hard-wired on when AWS_LAMBDA_FUNCTION_NAME is set, so an
// operator who enables USE_GOEMBEDB on the backup Lambda does not
// have to remember go-embedb Bug 13.
//
// Blob carve-out: the archive store (`.tar.gz`, `.sql.gz`, etc.
// produced by the dump drivers) is NOT touched by this helper. It
// keeps running on S3 / GCS / filesystem via buildArchiveStore in
// config.go. Only the metadata rows (tenants, projects, backup +
// restore runs, snapshots + samples, alerts dismissals, notify
// settings) ride through the embedded Mongo wire protocol here.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/FerretDB/FerretDB/ferretdb"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
)

// goEmbed is the booted state. Accessed through bootGoEmbed below;
// guards cold-start re-entry with a sync.Once, same shape smoke-lambda
// uses — a Lambda container may enter the handler many times, and
// re-opening the SQLite listener on each call would turn a sub-ms
// read into an expensive connect.
type goEmbed struct {
	FDB     *ferretdb.FerretDB
	Client  *mongo.Client
	URI     string
	ReplSet string
	// cancel stops the FerretDB.Run goroutine. Only reached from a
	// test / graceful-shutdown path; a Lambda container simply freezes.
	cancel context.CancelFunc
	// runDone is closed when FerretDB.Run returns, so a test can wait
	// for the listener to actually be down before tearing a temp dir.
	runDone chan struct{}
}

var (
	goEmbedOnce sync.Once
	goEmbedVal  *goEmbed
	goEmbedErr  error
)

// bootGoEmbed brings up go-embedb + the Mongo client once per process.
// Re-entry after a successful boot is a no-op; a failed boot is
// cached so every subsequent call fails fast rather than retrying a
// listener on an already-bound socket (which would print a cryptic
// "address already in use" on every request).
func bootGoEmbed(logger *slog.Logger) (*goEmbed, error) {
	goEmbedOnce.Do(func() {
		goEmbedVal, goEmbedErr = bootGoEmbedOnce(logger)
	})
	return goEmbedVal, goEmbedErr
}

func bootGoEmbedOnce(logger *slog.Logger) (*goEmbed, error) {
	dir := envOrDefault("GOEMBEDB_SQLITE_DIR", "/tmp/goembedb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("goembedb: mkdir sqlite dir %q: %w", dir, err)
	}
	replSet := envOrDefault("GOEMBEDB_REPLSET_NAME", "backup-rs")

	cfg := &ferretdb.Config{
		Logger:      logger.With("subsystem", "ferretdb"),
		Handler:     "sqlite",
		SQLiteURL:   "file:" + dir + "/",
		Listener:    ferretdb.ListenerConfig{TCP: "127.0.0.1:0"},
		ReplSetName: replSet,
	}

	// Replication is optional on long-lived hosts (ECS / VM / local
	// smoke) and mandatory on Lambda and Cloud Run, whose filesystems die
	// with the instance: an empty sink on each cold start reads as "this
	// backup never happened" and the scheduler re-runs it, on every
	// recycle. See replicationFromEnv.
	rep, err := replicationFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	if rep != nil {
		cfg.ReplicationStorage = rep
		logger.Info("goembedb replication configured",
			"backend", rep.Backend, "bucket", rep.S3Bucket+rep.GCSBucket, "prefix", rep.S3Prefix+rep.GCSPrefix,
			"region", rep.S3Region, "ackWaitLiveOnly", rep.AckWaitLiveOnly, "heartbeatTTL", rep.HeartbeatTTL)
	} else {
		logger.Warn("GOEMBEDB_GCS_BUCKET and GOEMBEDB_S3_BUCKET unset: running single-node, no replication")
	}

	fdb, err := ferretdb.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("goembedb: ferretdb.New: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		if runErr := fdb.Run(ctx); runErr != nil && !errors.Is(runErr, context.Canceled) {
			logger.Error("ferretdb.Run exited", "err", runErr)
		}
	}()

	uri := fdb.MongoDBURI()
	cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ccancel()
	// SetDirect: the embed advertises a single-host rs which a
	// non-direct mongo-driver waits to elect a primary against;
	// direct connection skips SDAM and pins to the loopback socket.
	// Same reasoning as smoke-lambda/main.go.
	client, err := mongo.Connect(cctx, options.Client().ApplyURI(uri).SetDirect(true))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("goembedb: mongo.Connect: %w", err)
	}
	if err := client.Ping(cctx, readpref.Primary()); err != nil {
		cancel()
		return nil, fmt.Errorf("goembedb: mongo ping: %w", err)
	}

	logger.Info("goembedb booted",
		"uri", uri, "replSet", replSet, "sqliteDir", dir,
		"replicationEnabled", cfg.ReplicationStorage != nil)

	return &goEmbed{
		FDB:     fdb,
		Client:  client,
		URI:     uri,
		ReplSet: replSet,
		cancel:  cancel,
		runDone: runDone,
	}, nil
}

// metaURIForGoEmbed returns a Mongo URI that the existing meta.Store
// mongo backend wiring can `ApplyURI` cleanly: direct-connection is
// forced via a query parameter so the four per-store `mongo.Connect`
// calls (tenant / run / snapshot / project) all skip SDAM against
// the single-node embedded replica set.
//
// A query parameter is used (rather than modifying meta/mongo.go to
// thread an `options.ClientOptions`) specifically to keep the meta
// backends untouched — one knob (`METADATA_URI`) still selects the
// server, which keeps every alternate backend (postgres / mysql /
// sqlite / colocated) identical to pre-goembedb.
func metaURIForGoEmbed(baseURI string) string {
	if baseURI == "" {
		return baseURI
	}
	sep := "?"
	for _, c := range baseURI {
		if c == '?' {
			sep = "&"
			break
		}
	}
	return baseURI + sep + "directConnection=true"
}

const defaultGoEmbedPrefix = "sc-component-backup--staging/"

// replicationFromEnv maps the GOEMBEDB_* env to go-embedb's replication
// config. GOEMBEDB_GCS_BUCKET wins over GOEMBEDB_S3_BUCKET.
//
// Lambda and Cloud Run get the same tuning: both freeze or throttle CPU
// between requests, so go-embedb's loops only run inside bk-tick, and
// both lose their filesystem with the instance, so a bucket is required.
//
// HeartbeatTTL defaults to 90m there, not the 3m other components use.
// bk-tick fires every 2 minutes, but the TTL also bounds how long a dead
// replica holds a writer slot, and a reclaim is what orphans an
// unreplayed write (the epoch bumps and peers refuse the old epoch's
// entries). A long TTL protects against that; its cost is dead weight in
// the slot table, handled by GOEMBEDB_MAX_REPLICAS. Handler.TickNow warns
// when the TTL drops below 2x the observed cadence.
func replicationFromEnv(getenv func(string) string) (*ferretdb.ReplicationStorageConfig, error) {
	or := func(name, def string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return def
	}
	lambda := getenv("AWS_LAMBDA_FUNCTION_NAME") != ""
	cloudRun := getenv("K_SERVICE") != ""

	var rep *ferretdb.ReplicationStorageConfig
	switch {
	case getenv("GOEMBEDB_GCS_BUCKET") != "":
		rep = &ferretdb.ReplicationStorageConfig{
			Backend:   "gcs",
			GCSBucket: getenv("GOEMBEDB_GCS_BUCKET"),
			GCSPrefix: or("GOEMBEDB_GCS_PREFIX", defaultGoEmbedPrefix),
		}
	case getenv("GOEMBEDB_S3_BUCKET") != "":
		rep = &ferretdb.ReplicationStorageConfig{
			Backend:  "s3",
			S3Bucket: getenv("GOEMBEDB_S3_BUCKET"),
			S3Prefix: or("GOEMBEDB_S3_PREFIX", defaultGoEmbedPrefix),
			S3Region: or("GOEMBEDB_S3_REGION", getenv("AWS_REGION")),
		}
	case lambda:
		return nil, fmt.Errorf("goembedb: GOEMBEDB_S3_BUCKET is required on Lambda: /tmp is per-container and ephemeral, which makes the scheduler re-run backups it already ran (empty sink on each cold start reads as 'never happened'). Set GOEMBEDB_S3_BUCKET (step 2 of the cutover) or leave USE_GOEMBEDB=0")
	case cloudRun:
		return nil, fmt.Errorf("goembedb: GOEMBEDB_GCS_BUCKET is required on Cloud Run (K_SERVICE=%q): the instance filesystem is in memory and is wiped on every scale-to-zero, which makes the scheduler re-run backups it already ran. Set GOEMBEDB_GCS_BUCKET or leave USE_GOEMBEDB=0", getenv("K_SERVICE"))
	default:
		return nil, nil
	}

	if n, err := strconv.Atoi(getenv("GOEMBEDB_MAX_REPLICAS")); err == nil && n > 0 {
		rep.MaxReplicas = n
	}
	if d, err := time.ParseDuration(getenv("GOEMBEDB_HEARTBEAT_TTL")); err == nil && d > 0 {
		rep.HeartbeatTTL = d
	}
	if lambda || cloudRun {
		if rep.HeartbeatTTL == 0 {
			rep.HeartbeatTTL = 90 * time.Minute
		}
		if lambda && rep.MaxReplicas == 0 {
			rep.MaxReplicas = 10
		}
		rep.AckWaitLiveOnly = true
	}
	switch getenv("GOEMBEDB_ACK_WAIT_LIVE_ONLY") {
	case "1", "true", "TRUE", "yes", "on":
		rep.AckWaitLiveOnly = true
	}
	return rep, nil
}

func envOrDefault(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
