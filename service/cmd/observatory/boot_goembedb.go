// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package main — go-embedb boot helper. Kept in its own file so the
// S3Store path (the default) remains readable without the Mongo /
// ferretdb dependency showing in main.go.
//
// Pattern mirrors go-embedb's cmd/smoke-lambda/main.go bootEmbed(): one
// cold-start boot, a package-scoped FerretDB instance plus a connected
// mongo.Client, every subsequent handler call reuses both. The Lambda-
// specific knobs (AckWaitLiveOnly, large HeartbeatTTL, a RecoveryTimeout
// sized against our own 300s function timeout, auto replicaId
// from AWS_LAMBDA_LOG_STREAM_NAME) are hard-wired on when
// AWS_LAMBDA_FUNCTION_NAME is set, so an operator who enables
// USE_GOEMBEDB does not have to remember Bug 13.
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

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"

	"github.com/FerretDB/FerretDB/ferretdb"

	"github.com/simple-container-com/sc-component-observatory/service/internal/storage"
)

// goEmbed is the booted state. Accessed through bootGoEmbed below;
// guards cold-start re-entry with a sync.Once, same shape smoke-lambda
// uses — a Lambda container may enter the handler many times, and
// re-opening the SQLite listener on each call would turn a sub-ms read
// into an expensive connect.
type goEmbed struct {
	FDB     *ferretdb.FerretDB
	Client  *mongo.Client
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
// Re-entry after a successful boot is a no-op; a failed boot is cached
// so every subsequent call fails fast rather than retrying a listener
// on an already-bound socket (which would print a cryptic "address
// already in use" on every request).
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
	replSet := envOrDefault("GOEMBEDB_REPLSET_NAME", "observatory")

	cfg := &ferretdb.Config{
		Logger:      logger.With("subsystem", "ferretdb"),
		Handler:     "sqlite",
		SQLiteURL:   "file:" + dir + "/",
		Listener:    ferretdb.ListenerConfig{TCP: "127.0.0.1:0"},
		ReplSetName: replSet,
	}

	// Shared storage. OPTIONAL on long-lived hosts (ECS / VM / local
	// smoke) — a single-node embed is a valid "just put it in sqlite"
	// deploy because the one writer keeps state across requests.
	//
	// HARD-REQUIRED on Lambda. Lambda's `/tmp` is per-container and dies
	// with every container recycle, so "no bucket" means every warm
	// container runs its own ephemeral store. For observatory specifically
	// that **resets up/down edge state across cold starts, producing
	// spurious edges** — the exact thing this component's alerting
	// exists to detect.
	//
	// So on Lambda, refuse to boot rather than warn. Operator either
	// sets GOEMBEDB_S3_BUCKET (step 2 of the cutover) or leaves
	// USE_GOEMBEDB=0; there is no silent middle ground.
	//
	// What the paragraphs above USED to get wrong, and why the wording
	// changed from "replication substrate" to "shared storage": all of it
	// was true and it still licensed a configuration that lost every
	// document on every cold start. Before go-embedb #32 the S3 layer was
	// a *replication* substrate only — every read path was keyed on the
	// slot manager's LiveWriters() and nothing ever replayed a replica's
	// own log, so state survived because another LIVE replica had applied
	// it. A Lambda has normally zero or one container, so there was never
	// an overlapping peer and setting the bucket bought nothing for the
	// sequential case. Live-caught 2026-11-24: a verified ~9100-document
	// migration read back zero rows after the next deploy. #32 adds the
	// recovery path that makes the bucket a durability substrate too, so
	// "set the bucket" is finally the remedy this comment always claimed
	// it was. Do not weaken the refusal below: without a bucket there is
	// still nothing to recover from.
	rep, err := replicationFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	if rep != nil {
		cfg.ReplicationStorage = rep
		logger.Info("goembedb replication configured", append(replicationLogAttrs(rep),
			"ackWaitLiveOnly", rep.AckWaitLiveOnly, "heartbeatTTL", rep.HeartbeatTTL,
			"recoveryTimeout", rep.RecoveryTimeout)...)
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
	// SetDirect: the embed advertises a single-host rs which a non-
	// direct mongo-driver waits to elect a primary against; direct
	// connection skips SDAM and pins to the loopback socket. Same
	// reasoning as smoke-lambda/main.go:229.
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
		ReplSet: replSet,
		cancel:  cancel,
		runDone: runDone,
	}, nil
}

// replicationFromEnv maps the GOEMBEDB_* env to go-embedb's replication
// config. GOEMBEDB_GCS_BUCKET wins over GOEMBEDB_S3_BUCKET. Cloud Run is
// treated like Lambda: the instance filesystem dies with the instance and
// CPU is throttled between requests, so renewal happens only in hc-tick.
// There a bucket is mandatory and the tick-driven defaults apply.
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
			GCSPrefix: or("GOEMBEDB_GCS_PREFIX", storage.DefaultGoEmbedS3Prefix),
		}
	case getenv("GOEMBEDB_S3_BUCKET") != "":
		rep = &ferretdb.ReplicationStorageConfig{
			Backend:  "s3",
			S3Bucket: getenv("GOEMBEDB_S3_BUCKET"),
			S3Prefix: or("GOEMBEDB_S3_PREFIX", storage.DefaultGoEmbedS3Prefix),
			S3Region: or("GOEMBEDB_S3_REGION", getenv("AWS_REGION")),
		}
	case lambda:
		return nil, fmt.Errorf("goembedb: GOEMBEDB_S3_BUCKET is required on Lambda: /tmp is per-container and ephemeral, which resets observatory's up/down edge state across container recycles and produces spurious alerts. Set GOEMBEDB_S3_BUCKET (step 2 of the cutover) or leave USE_GOEMBEDB=0")
	case cloudRun:
		return nil, fmt.Errorf("goembedb: GOEMBEDB_GCS_BUCKET is required on Cloud Run (K_SERVICE=%q): the instance filesystem is in memory and is wiped on every scale-to-zero, which resets observatory's up/down edge state and produces spurious alerts. Set GOEMBEDB_GCS_BUCKET or leave USE_GOEMBEDB=0", getenv("K_SERVICE"))
	default:
		return nil, nil
	}
	applyReplicationKnobsFrom(rep, lambda || cloudRun, getenv)
	return rep, nil
}

// applyReplicationKnobs resolves every go-embedb replication knob that is
// not simply "copy the env var in": the explicit env overrides first, then
// the Lambda-correctness defaults for anything still unset.
//
// Extracted from bootGoEmbedOnce so the defaults are assertable without
// standing up a FerretDB instance against a real bucket — the boot path
// calls this and nothing else, so there is no second implementation to
// drift. `lambda` is passed rather than read from the environment for the
// same reason.
//
// Explicit env overrides win so a long-lived deploy (ECS / VM) can turn
// the Lambda defaults off, but the common case — observatory IS a Lambda —
// gets Bug 13 right without the operator remembering it.
func applyReplicationKnobs(rep *ferretdb.ReplicationStorageConfig, lambda bool) {
	applyReplicationKnobsFrom(rep, lambda, os.Getenv)
}

func applyReplicationKnobsFrom(rep *ferretdb.ReplicationStorageConfig, lambda bool, getenv func(string) string) {
	if max := envIntOrZero(getenv("GOEMBEDB_MAX_REPLICAS")); max > 0 {
		rep.MaxReplicas = max
	}

	if ttl := envDurationOrZero(getenv("GOEMBEDB_HEARTBEAT_TTL")); ttl > 0 {
		rep.HeartbeatTTL = ttl
	}

	if rt := envDurationOrZero(getenv("GOEMBEDB_RECOVERY_TIMEOUT")); rt > 0 {
		rep.RecoveryTimeout = rt
	}

	if lambda {
		if rep.HeartbeatTTL == 0 {
			// 15m, NOT 3m, and the number comes from this component's
			// own tick cadence rather than being picked.
			//
			// go-embedb's loops no longer run on their own tickers
			// here — a frozen Lambda does not tick, so they never
			// fired. They are driven from the EventBridge `hc-tick`
			// rule, which is `rate(5 minutes)`. A heartbeat TTL has
			// to outlast that cadence with margin or the slot is
			// renewed on every tick and still reads as EXPIRED to
			// peers in between, which from the outside is
			// indistinguishable from never renewing: peers see a dead
			// replica, LiveWriters is empty, no readers start.
			//
			// 3x the cadence tolerates two missed ticks.
			// Handler.TickNow warns when the TTL is under 2x the
			// cadence it actually observes, so re-timing hc-tick
			// without revisiting this shows up in the log.
			rep.HeartbeatTTL = 15 * time.Minute
		}

		if rep.MaxReplicas == 0 {
			rep.MaxReplicas = 10
		}

		rep.AckWaitLiveOnly = true

		// go-embedb #32's cold-start log replay. Its own default is 90s,
		// chosen to stay under a typical function timeout; ours is
		// `timeout: 300` (set for the chunked migration), so we can
		// afford more — and the FIRST start after the #32 pin needs it.
		// Recovery resumes from SnapshotMeta.AppliedOffsets, which
		// snapshots written by the pre-#32 code do not carry, so that one
		// start has no inherited watermark and replays every slot from
		// zero. Every later start inherits a watermark and is cheap.
		//
		// 240s not 300s: a replay that overruns is deliberately fatal
		// inside go-embedb, and a loud boot failure we can read is worth
		// more than a request timeout with nothing logged. Keep this
		// strictly below the Lambda timeout so the engine is the thing
		// that gives up first.
		if rep.RecoveryTimeout == 0 {
			rep.RecoveryTimeout = 240 * time.Second
		}
	}

	// Explicit override still wins (useful for a non-Lambda deploy that
	// nonetheless wants live-only — e.g. a smoke).
	if envBool(getenv("GOEMBEDB_ACK_WAIT_LIVE_ONLY")) {
		rep.AckWaitLiveOnly = true
	}
}

// goEmbedPrefix is the replication prefix the migration endpoint must
// exclude from the source listing. It follows the backend
// replicationFromEnv picks (GCS wins over S3), so an operator who
// overrides GOEMBEDB_GCS_PREFIX or GOEMBEDB_S3_PREFIX cannot move the
// replication records out from under the exclusion.
func goEmbedPrefix(getenv func(string) string) string {
	name := "GOEMBEDB_S3_PREFIX"
	if getenv("GOEMBEDB_GCS_BUCKET") != "" {
		name = "GOEMBEDB_GCS_PREFIX"
	}
	if v := getenv(name); v != "" {
		return v
	}
	return storage.DefaultGoEmbedS3Prefix
}

// replicationLogAttrs names the bucket, prefix and (S3 only) region of
// the backend actually in use.
func replicationLogAttrs(rep *ferretdb.ReplicationStorageConfig) []any {
	if rep.Backend == "gcs" {
		return []any{"backend", rep.Backend, "bucket", rep.GCSBucket, "prefix", rep.GCSPrefix}
	}
	return []any{"backend", rep.Backend, "bucket", rep.S3Bucket, "prefix", rep.S3Prefix, "region", rep.S3Region}
}

func envOrDefault(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envIntOrZero(v string) int {
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func envDurationOrZero(v string) time.Duration {
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0
	}
	return d
}

func envBool(v string) bool {
	switch v {
	case "1", "true", "TRUE", "yes", "on":
		return true
	}
	return false
}
