// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package observatory

import (
	"strings"
	"testing"
)

func TestDeployedServiceURL(t *testing.T) {
	cases := map[string]string{
		`{"_deployed_service":{"Outputs":{"_endpoint_url":{"Value":"https://svc-x.a.run.app"}}}}`:                                        "https://svc-x.a.run.app",
		`{"_deployed_service":{"Outputs":{"s-cloudrun-url":{"Value":"https://c.a.run.app"},"s-cloudrun-name":{"Value":"n"}}}}`:           "https://c.a.run.app",
		`{"_deployed_service":{"Outputs":{"_endpoint_url":{"Value":"https://e"},"infra-x-staging-function-url":{"Value":"https://f"}}}}`: "https://f",
		`{"_deployed_service":"https://bare"}`:      "https://bare",
		`{"_deployed_service":{"url":"https://u"}}`: "https://u",
	}
	for in, want := range cases {
		if got, ok := DeployedServiceURL([]byte(in)); !ok || got != want {
			t.Errorf("%s: got %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "{}", "not json", `{"_deployed_service":{"Outputs":{"s-cloudrun-name":{"Value":"n"}}}}`} {
		if got, ok := DeployedServiceURL([]byte(in)); ok {
			t.Errorf("%q must not resolve, got %q", in, got)
		}
	}
	if !strings.HasSuffix(ServiceURLExport("my"), "-service-url") {
		t.Fatal("export name changed: consumers look it up by this exact key")
	}
}

func TestParentServiceURL_NoParent(t *testing.T) {
	if _, err := parentServiceURL(nil, "c", "r", nil); err == nil {
		t.Fatal("no parent must be an error, not an empty URL")
	}
}
