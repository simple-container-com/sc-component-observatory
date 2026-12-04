// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"slices"
	"testing"

	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"

	observatoryApi "github.com/simple-container-com/sc-component-observatory/api"
)

func TestSchema_ComponentProvisionOnlyFields(t *testing.T) {
	m := schema(t).GetComponentProvisionOnlyFields()
	if len(m) != 1 {
		t.Fatalf("component_provision_only_fields = %v, want one entry for %q", m, observatoryApi.ResourceType)
	}
	got := slices.Sorted(slices.Values(m[observatoryApi.ResourceType].GetValues()))
	want := []string{"acceptLegacyTenantKey", "migrationToken", "operatorPassword", "operatorSigningKey", "schedulerToken"}
	if !slices.Equal(got, want) {
		t.Errorf("provision-only fields = %v, want %v", got, want)
	}
	for _, k := range []string{"signingKey", "deregisterOnDestroy"} {
		if slices.Contains(got, k) {
			t.Errorf("%s is read by the consumer side and must never be provision-only", k)
		}
	}
}

func TestProcessorConfig_TemplateTypeFromRequest(t *testing.T) {
	p := &observatoryPlugin{}
	if got := p.processorConfig(&scpluginv1.ComputeProcessRequest{TemplateType: " gcp-gke-autopilot "}, nil).TemplateType; got != "gcp-gke-autopilot" {
		t.Errorf("TemplateType = %q", got)
	}
	if got := p.processorConfig(&scpluginv1.ComputeProcessRequest{}, nil).TemplateType; got != "" {
		t.Errorf("TemplateType from an older core = %q, want empty", got)
	}
}

func TestProcessorConfig_ProjectFromHeader(t *testing.T) {
	p := &observatoryPlugin{}
	req := &scpluginv1.ComputeProcessRequest{Header: &scpluginv1.RequestHeader{StackName: "app--staging", ProjectName: "app"}}
	if got := p.processorConfig(req, nil).Project; got != "app" {
		t.Errorf("Project = %q, want the header's project_name", got)
	}
	if got := p.processorConfig(&scpluginv1.ComputeProcessRequest{}, nil).Project; got != "" {
		t.Errorf("Project from an older core = %q, want empty", got)
	}
}
