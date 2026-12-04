// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Command derive-project-key prints one consumer project's signingKey secret
// value.
//
//	printf %s "$MASTER" | go run ./cmd/derive-project-key <project>
//
// The master signingKey is read from stdin (one trailing newline is
// dropped); the result is printed without a trailing newline.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/simple-container-com/sc-component-observatory/api"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] == "" {
		fmt.Fprintln(os.Stderr, "usage: derive-project-key <project> < master-signing-key")
		os.Exit(2)
	}
	b, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read master key:", err)
		os.Exit(1)
	}
	master := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if len(master) < 32 {
		fmt.Fprintf(os.Stderr, "master signingKey must be at least 32 bytes, got %d\n", len(master))
		os.Exit(1)
	}
	fmt.Print(api.ProjectSigningKey(master, os.Args[1]))
}
