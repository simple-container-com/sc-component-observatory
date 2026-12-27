// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package observatory

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// registrationKubeconfigField is an optional kubeconfig used by ComputeProcess
// when the observatory service has only a cluster-local URL. SC's ComputeProcess
// runs beside the operator's SC binary, not inside the cluster, so a direct
// tenant-registration POST cannot resolve *.svc.cluster.local there.
const registrationKubeconfigField = "registrationKubeconfig"

// The tunnel is retried because one stalled kubectl port-forward (a single lost
// connection to the API server) used to fail the whole deploy.
var (
	tunnelAttempts     = 3
	tunnelReadyTimeout = 10 * time.Second
	tunnelRetryPause   = 500 * time.Millisecond
)

// registrationURLForCompute returns the URL ComputeProcess should use for its
// tenant-registration POST. A cluster-local URL plus registrationKubeconfig
// gets a short-lived localhost tunnel; the URL injected into consumers stays
// the original in-cluster service URL.
func registrationURLForCompute(ctx context.Context, raw map[string]any, serviceURL string) (string, func(), error) {
	kubeconfig, _ := raw[registrationKubeconfigField].(string)
	if strings.TrimSpace(kubeconfig) == "" || isPublicURL(serviceURL) {
		// A public ingress URL is reachable from the SC host as it is; only a
		// cluster-local one needs the port-forward.
		return serviceURL, func() {}, nil
	}
	target, err := parseClusterServiceURL(serviceURL)
	if err != nil {
		return "", nil, fmt.Errorf("%s is set: %w", registrationKubeconfigField, err)
	}
	return forwardClusterService(ctx, kubeconfig, target)
}

type clusterServiceTarget struct {
	namespace string
	service   string
	port      int
}

// isPublicURL reports whether raw names a host outside the cluster's service
// DNS. A URL that does not parse is not public, so it still reports an error.
func isPublicURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return false
	}
	return !strings.HasSuffix(strings.TrimSuffix(u.Hostname(), "."), ".svc.cluster.local")
}

func parseClusterServiceURL(raw string) (clusterServiceTarget, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return clusterServiceTarget{}, fmt.Errorf("parse service URL: %w", err)
	}
	if u.Scheme != "http" {
		return clusterServiceTarget{}, fmt.Errorf("registration tunnel supports an http service URL, got %q", raw)
	}
	parts := strings.Split(u.Hostname(), ".")
	if len(parts) != 5 || parts[2] != "svc" || parts[3] != "cluster" || parts[4] != "local" || parts[0] == "" || parts[1] == "" {
		return clusterServiceTarget{}, fmt.Errorf("service URL %q is not <service>.<namespace>.svc.cluster.local", raw)
	}
	port := 80
	if p := u.Port(); p != "" {
		port, err = strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return clusterServiceTarget{}, fmt.Errorf("invalid service port in %q", raw)
		}
	}
	return clusterServiceTarget{namespace: parts[1], service: parts[0], port: port}, nil
}

// forwardClusterService runs kubectl only for the registration call. It is an
// optional path for k3s/Kubernetes operators; existing public service URLs
// never spawn a process or require kubectl on the SC host.
func forwardClusterService(ctx context.Context, kubeconfig string, target clusterServiceTarget) (string, func(), error) {
	if _, err := exec.LookPath("kubectl"); err != nil {
		return "", nil, fmt.Errorf("%s requires kubectl on the SC host: %w", registrationKubeconfigField, err)
	}
	f, err := os.CreateTemp("", "sc-observatory-registration-kubeconfig-*")
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	defer os.Remove(path)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return "", nil, err
	}
	if _, err := f.WriteString(kubeconfig); err != nil {
		f.Close()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		return "", nil, err
	}

	var lastErr error
	for attempt := 1; attempt <= tunnelAttempts; attempt++ {
		address, cleanup, err := startTunnel(ctx, path, target)
		if err == nil {
			return "http://" + address, cleanup, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		if attempt < tunnelAttempts {
			select {
			case <-ctx.Done():
			case <-time.After(tunnelRetryPause):
			}
		}
	}
	return "", nil, fmt.Errorf("registration tunnel failed after %d attempts: %w", tunnelAttempts, lastErr)
}

// startTunnel starts one kubectl port-forward and waits until its local port
// accepts connections. A fresh process per attempt matters: when the first API
// request of a port-forward is lost (a dropped SYN to the API server), kubectl
// stalls on it, and waiting longer on that same process does not help.
func startTunnel(ctx context.Context, kubeconfigPath string, target clusterServiceTarget) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	localPort := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return "", nil, err
	}

	tunnelCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(tunnelCtx, "kubectl", "--kubeconfig", kubeconfigPath,
		"--namespace", target.namespace, "port-forward", "--address", "127.0.0.1",
		"service/"+target.service, fmt.Sprintf("%d:%d", localPort, target.port))
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, fmt.Errorf("start registration tunnel: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	cleanup := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}

	address := fmt.Sprintf("127.0.0.1:%d", localPort)
	deadline := time.NewTimer(tunnelReadyTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			cancel()
			return "", nil, fmt.Errorf("registration tunnel exited before ready: %v: %s", err, strings.TrimSpace(output.String()))
		case <-ctx.Done():
			cleanup()
			return "", nil, ctx.Err()
		case <-deadline.C:
			cleanup()
			return "", nil, fmt.Errorf("registration tunnel was not ready within %s: %s", tunnelReadyTimeout, strings.TrimSpace(output.String()))
		case <-ticker.C:
			conn, dialErr := net.DialTimeout("tcp", address, 200*time.Millisecond)
			if dialErr == nil {
				conn.Close()
				return address, cleanup, nil
			}
		}
	}
}
