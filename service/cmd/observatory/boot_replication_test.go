// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/storage"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestReplicationFromEnv(t *testing.T) {
	t.Run("gcs on cloud run", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{"K_SERVICE": "s-observatory", "GOEMBEDB_GCS_BUCKET": "state"}))
		if err != nil {
			t.Fatal(err)
		}
		if rep.Backend != "gcs" || rep.GCSBucket != "state" || rep.GCSPrefix != storage.DefaultGoEmbedS3Prefix || rep.S3Bucket != "" {
			t.Fatalf("got %+v", rep)
		}
		if rep.HeartbeatTTL != 15*time.Minute || !rep.AckWaitLiveOnly || rep.RecoveryTimeout != 240*time.Second {
			t.Fatalf("cloud run must get the tick-driven tuning, got ttl=%v liveOnly=%v recovery=%v",
				rep.HeartbeatTTL, rep.AckWaitLiveOnly, rep.RecoveryTimeout)
		}
	})

	t.Run("gcs wins over s3", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{
			"GOEMBEDB_GCS_BUCKET": "g", "GOEMBEDB_GCS_PREFIX": "p/", "GOEMBEDB_S3_BUCKET": "s",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if rep.Backend != "gcs" || rep.GCSBucket != "g" || rep.GCSPrefix != "p/" || rep.S3Bucket != "" {
			t.Fatalf("got %+v", rep)
		}
	})

	t.Run("s3 fallback when no gcs bucket", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{"GOEMBEDB_S3_BUCKET": "s", "GOEMBEDB_S3_PREFIX": "x/"}))
		if err != nil {
			t.Fatal(err)
		}
		if rep.Backend != "s3" || rep.S3Bucket != "s" || rep.S3Prefix != "x/" || rep.GCSBucket != "" {
			t.Fatalf("got %+v", rep)
		}
		if rep.HeartbeatTTL != 0 || rep.AckWaitLiveOnly || rep.MaxReplicas != 0 {
			t.Fatalf("long-lived host must keep engine defaults, got %+v", rep)
		}
	})

	t.Run("s3 on lambda unchanged", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{
			"AWS_LAMBDA_FUNCTION_NAME": "fn", "GOEMBEDB_S3_BUCKET": "s", "AWS_REGION": "eu-west-1",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if rep.Backend != "s3" || rep.S3Region != "eu-west-1" || rep.S3Prefix != storage.DefaultGoEmbedS3Prefix ||
			rep.MaxReplicas != 10 || rep.HeartbeatTTL != 15*time.Minute || !rep.AckWaitLiveOnly ||
			rep.RecoveryTimeout != 240*time.Second {
			t.Fatalf("got %+v", rep)
		}
	})

	t.Run("cloud run without bucket refuses", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{"K_SERVICE": "s-observatory"}))
		if err == nil || rep != nil || !strings.Contains(err.Error(), "GOEMBEDB_GCS_BUCKET is required on Cloud Run") {
			t.Fatalf("got %+v, %v", rep, err)
		}
	})

	t.Run("cloud run with only s3 bucket still replicates", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{"K_SERVICE": "s", "GOEMBEDB_S3_BUCKET": "s"}))
		if err != nil || rep.Backend != "s3" || !rep.AckWaitLiveOnly {
			t.Fatalf("got %+v, %v", rep, err)
		}
	})

	t.Run("lambda without bucket refuses", func(t *testing.T) {
		_, err := replicationFromEnv(envMap(map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "fn"}))
		if err == nil || !strings.Contains(err.Error(), "GOEMBEDB_S3_BUCKET is required on Lambda") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("local single node allowed", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(nil))
		if err != nil || rep != nil {
			t.Fatalf("got %+v, %v", rep, err)
		}
	})
}

func TestBuildObjectStore_GCS(t *testing.T) {
	t.Setenv("STORAGE_TYPE", "gcs")
	t.Setenv("STORAGE_BUCKET", "")
	if _, _, err := buildObjectStore(context.Background()); err == nil || !strings.Contains(err.Error(), "STORAGE_BUCKET is required when STORAGE_TYPE=gcs") {
		t.Fatalf("got %v", err)
	}
	t.Setenv("STORAGE_TYPE", "azure")
	if _, _, err := buildObjectStore(context.Background()); err == nil || !strings.Contains(err.Error(), `"gcs"`) {
		t.Fatalf("unsupported type must list gcs, got %v", err)
	}
}

func TestGCPProviderConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		env    map[string]string
		onGCP  bool
		projID string
	}{
		"cloudrun template": {map[string]string{"SC_COMPUTE": "cloudrun", "GOOGLE_CLOUD_PROJECT": "p", "GOOGLE_CLOUD_REGION": "europe-west1"}, true, "p"},
		"bare cloud run":    {map[string]string{"K_SERVICE": "obs"}, true, ""},
		"project only":      {map[string]string{"GOOGLE_CLOUD_PROJECT": "p"}, true, "p"},
		"lambda":            {map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "fn", "AWS_REGION": "eu-central-1"}, false, ""},
		"local":             {nil, false, ""},
	} {
		cfg, on := gcpProviderConfig(envMap(tc.env))
		if on != tc.onGCP || cfg.ProjectID != tc.projID {
			t.Errorf("%s: on=%v cfg=%+v", name, on, cfg)
		}
	}
	cfg, _ := gcpProviderConfig(envMap(map[string]string{"SC_COMPUTE": "cloudrun", "GOOGLE_CLOUD_PROJECT": "p", "GOOGLE_CLOUD_REGION": "europe-west1"}))
	if cfg.DefaultRegion != "europe-west1" {
		t.Errorf("region = %q", cfg.DefaultRegion)
	}
}
