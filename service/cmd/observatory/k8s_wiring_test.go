// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import "testing"

func TestStorageEndpointAcceptsBothNames(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"none":        {map[string]string{}, ""},
		"observatory": {map[string]string{"STORAGE_ENDPOINT_URL": "https://a"}, "https://a"},
		"backup name": {map[string]string{"STORAGE_ENDPOINT": "https://b"}, "https://b"},
		"url wins":    {map[string]string{"STORAGE_ENDPOINT_URL": "https://a", "STORAGE_ENDPOINT": "https://b"}, "https://a"},
	} {
		if got := storageEndpoint(env(tc.env)); got != tc.want {
			t.Errorf("%s: got %q want %q", name, got, tc.want)
		}
	}
}
