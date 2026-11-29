// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package observatory

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

// ServiceURLExport is the parent-stack export the component's own Provision
// publishes, so a consumer's ComputeProcess can find the service without a
// custom hostname. SC core does not pass the dispatched template's outputs
// to consumer-side ComputeProcess.
func ServiceURLExport(resName string) string { return resName + "-service-url" }

// DeployedServiceURL reads the dispatched template's URL off a Provision
// request's DependencyOutputsJson._deployed_service: a bare string, {url},
// or a PluginResourceOutput whose Outputs carry *-function-url /
// *-lambda-url (aws-lambda), _endpoint_url or *-cloudrun-url (cloudrun).
func DeployedServiceURL(depOutputsJSON []byte) (string, bool) {
	if len(depOutputsJSON) == 0 {
		return "", false
	}
	var m map[string]any
	if err := json.Unmarshal(depOutputsJSON, &m); err != nil {
		return "", false
	}
	if v, ok := m["_deployed_service"].(string); ok && v != "" {
		return v, true
	}
	ds, ok := m["_deployed_service"].(map[string]any)
	if !ok {
		return "", false
	}
	if v, ok := ds["url"].(string); ok && v != "" {
		return v, true
	}
	outs, ok := ds["Outputs"].(map[string]any)
	if !ok {
		return "", false
	}
	value := func(raw any) string {
		obj, _ := raw.(map[string]any)
		v, _ := obj["Value"].(string)
		return v
	}
	for _, suffix := range []string{"-function-url", "-lambda-url"} {
		for k, raw := range outs {
			if strings.HasSuffix(k, suffix) {
				if v := value(raw); v != "" {
					return v, true
				}
			}
		}
	}
	if v := value(outs["_endpoint_url"]); v != "" {
		return v, true
	}
	for k, raw := range outs {
		if strings.HasSuffix(k, "-cloudrun-url") {
			if v := value(raw); v != "" {
				return v, true
			}
		}
	}
	return "", false
}

// parentServiceURL reads ServiceURLExport(resName) off the parent stack.
func parentServiceURL(ctx *sdk.Context, childStack, resName string, parent *pApi.ParentInfo) (string, error) {
	if parent == nil || parent.FullReference == "" {
		return "", errors.New("no parent stack to read the service URL from")
	}
	ref, err := sdk.NewStackReference(ctx, fmt.Sprintf("%s--%s--%s--observatory-url-ref", childStack, resName, parent.FullReference),
		&sdk.StackReferenceArgs{Name: sdk.String(parent.FullReference).ToStringOutput()})
	if err != nil {
		return "", errors.Wrap(err, "open parent stack reference")
	}
	details, err := ref.GetOutputDetails(ServiceURLExport(resName))
	if err != nil {
		return "", errors.Wrapf(err, "read %s from the parent stack", ServiceURLExport(resName))
	}
	s, _ := details.Value.(string)
	if s == "" {
		return "", errors.Errorf("parent stack %s has no %s; provision the parent with this plugin version first", parent.FullReference, ServiceURLExport(resName))
	}
	return normalizeURL(s), nil
}
