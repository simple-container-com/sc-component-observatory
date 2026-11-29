// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"slices"
	"testing"
)

func TestGoEmbedPrefix_FollowsTheReplicationBackend(t *testing.T) {
	gcs := envMap(map[string]string{"GOEMBEDB_GCS_BUCKET": "b", "GOEMBEDB_GCS_PREFIX": "gcs-custom/", "GOEMBEDB_S3_PREFIX": "s3-custom/"})
	rep, err := replicationFromEnv(gcs)
	if err != nil {
		t.Fatal(err)
	}
	if got := goEmbedPrefix(gcs); got != "gcs-custom/" || got != rep.GCSPrefix {
		t.Fatalf("GCS exclude prefix = %q, replication writes under %q", got, rep.GCSPrefix)
	}
	s3 := envMap(map[string]string{"GOEMBEDB_S3_BUCKET": "b", "GOEMBEDB_S3_PREFIX": "s3-custom/"})
	if got := goEmbedPrefix(s3); got != "s3-custom/" {
		t.Fatalf("S3 exclude prefix = %q", got)
	}
}

func TestBucketStorageIncludesGCS(t *testing.T) {
	if !isBucketStorage("gcs") || !isBucketStorage("s3") || isBucketStorage("filesystem") {
		t.Fatal("s3 and gcs stores are migration sources; filesystem is not")
	}
}

func TestBackendLabel_NamesTheRealStorage(t *testing.T) {
	for _, c := range []struct {
		embed bool
		st    string
		want  string
	}{{true, "gcs", "goembedb"}, {false, "gcs", "gcs"}, {false, "filesystem", "filesystem"}, {false, "s3", "s3"}} {
		if got := backendLabel(c.embed, c.st); got != c.want {
			t.Errorf("backendLabel(%v, %q) = %q, want %q", c.embed, c.st, got, c.want)
		}
	}
}

func TestReplicationLogAttrs_NamesOnlyTheActiveBackend(t *testing.T) {
	rep, err := replicationFromEnv(envMap(map[string]string{"GOEMBEDB_GCS_BUCKET": "gb", "AWS_REGION": "eu-central-1"}))
	if err != nil {
		t.Fatal(err)
	}
	attrs := replicationLogAttrs(rep)
	if slices.Contains(attrs, any("region")) || !slices.Contains(attrs, any("gb")) {
		t.Fatalf("GCS attrs = %v", attrs)
	}
}
