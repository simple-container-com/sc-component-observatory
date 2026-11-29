// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	observatoryApi "github.com/simple-container-com/sc-component-observatory/api"
)

// The cloudrun block must resolve through the same pipeline as the AWS
// keys: a literal placeholder left in GOEMBEDB_GCS_BUCKET or the
// scheduler appToken is a boot failure or a tick that 401s forever.
func TestComponentDefaults_CloudRunBlockResolves(t *testing.T) {
	resolved := resolveDefaults(t, map[string]string{
		"scheduler-token": "tok-from-preprovision",
		"self-url":        "https://monitor.example.com",
		"storage-bucket":  "observatory-data--staging",
		"storage-region":  "eu-central-1",
	})
	cr, ok := resolved["cloudrun"].(map[string]any)
	if !ok {
		t.Fatalf("defaults have no cloudrun block: %#v", resolved["cloudrun"])
	}
	if cr["maxInstances"] != float64(1) || cr["cpuIdle"] != true {
		t.Errorf("maxInstances/cpuIdle = %#v/%#v", cr["maxInstances"], cr["cpuIdle"])
	}
	if st, _ := cr["storage"].(map[string]any); st["type"] != "gcs" {
		t.Errorf("cloudrun.storage = %#v, want type gcs", cr["storage"])
	}

	env, _ := cr["env"].(map[string]any)
	if env["GOEMBEDB_GCS_BUCKET"] != "observatory-data--staging" {
		t.Errorf("GOEMBEDB_GCS_BUCKET = %#v", env["GOEMBEDB_GCS_BUCKET"])
	}
	for _, blank := range []string{"GOEMBEDB_S3_BUCKET", "STORAGE_REGION"} {
		if v, present := env[blank]; !present || v != "" {
			t.Errorf("%s must be present and empty so the template drops the AWS-only value, got %#v (present=%v)", blank, v, present)
		}
	}

	roles, _ := cr["bucketRoles"].([]any)
	if len(roles) != 1 || !reflect.DeepEqual(roles[0], map[string]any{"bucket": "observatory-data--staging", "role": "roles/storage.objectAdmin"}) {
		t.Errorf("bucketRoles = %#v", cr["bucketRoles"])
	}
	if got := cr["roles"]; !reflect.DeepEqual(got, []any{"roles/logging.viewer", "roles/monitoring.viewer", "roles/run.viewer"}) {
		t.Errorf("roles = %#v", got)
	}

	scheds, _ := cr["schedules"].([]any)
	if len(scheds) != 1 {
		t.Fatalf("schedules = %#v", cr["schedules"])
	}
	s := scheds[0].(map[string]any)
	want := map[string]any{
		"name": "hc-tick", "cron": "*/5 * * * *", "path": "/api/v1/scheduler/healthcheck/tick",
		"method": "POST", "body": "{}", "appToken": "tok-from-preprovision",
	}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("schedule = %#v, want %#v", s, want)
	}
}

// The Cloud Scheduler job must hit the same route the EventBridge rule
// does; drifting one without the other leaves a cloud without a sweep.
func TestComponentDefaults_CloudRunScheduleMirrorsLambda(t *testing.T) {
	d := decodeDefaults(t)
	lambdaReq := scheduleRequestOf(t, d)
	s := d["cloudrun"].(map[string]any)["schedules"].([]any)[0].(map[string]any)
	path, _ := s["path"].(string)
	if path == "" || !containsAll(lambdaReq, `"path":"`+path+`"`, `"body":"{}"`, `"httpMethod":"POST"`) {
		t.Fatalf("cloudrun schedule %#v does not mirror the lambda request %s", s, lambdaReq)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

func TestComponentAllowedOverrides_IncludesCloudRun(t *testing.T) {
	allowed := schema(t).ComponentAllowedOverrides[observatoryApi.ResourceType]
	if allowed == nil || !slices.Contains(allowed.Values, "cloudrun") {
		t.Fatal("operators must be able to override the cloudrun block")
	}
}
