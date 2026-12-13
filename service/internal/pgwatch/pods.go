// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package pgwatch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

const (
	saDir          = "/var/run/secrets/kubernetes.io/serviceaccount"
	maxPodListBody = 32 << 20
	// SpiloSelector selects the Zalando operator's database pods.
	SpiloSelector = "application=spilo"
	clusterLabel  = "cluster-name"
)

// Pod is the slice of a pod this package needs.
type Pod struct {
	Namespace string
	Name      string
	Cluster   string
	IP        string
	Ready     bool
}

// PodLister lists the database pods of every namespace.
type PodLister interface {
	ListSpiloPods(ctx context.Context) ([]Pod, error)
}

type podList struct {
	Items []struct {
		Metadata struct {
			Name      string            `json:"name"`
			Namespace string            `json:"namespace"`
			Labels    map[string]string `json:"labels"`
		} `json:"metadata"`
		Status struct {
			PodIP      string `json:"podIP"`
			Phase      string `json:"phase"`
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	} `json:"items"`
}

// ParsePods turns a PodList body into Pods, sorted by namespace and name. Pods
// without the cluster-name label are dropped: they are not a Patroni member.
func ParsePods(body []byte) ([]Pod, error) {
	var l podList
	if err := json.Unmarshal(body, &l); err != nil {
		return nil, fmt.Errorf("pod list: %w", err)
	}
	var out []Pod
	for _, it := range l.Items {
		cluster := it.Metadata.Labels[clusterLabel]
		if cluster == "" {
			continue
		}
		ready := false
		for _, c := range it.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				ready = true
			}
		}
		out = append(out, Pod{
			Namespace: it.Metadata.Namespace, Name: it.Metadata.Name, Cluster: cluster,
			IP: it.Status.PodIP, Ready: ready && it.Status.Phase == "Running",
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// InClusterPods lists pods through the pod's own ServiceAccount.
type InClusterPods struct {
	base  string
	token func() (string, error)
	hc    *http.Client
}

// NewInClusterPods fails outside a cluster.
func NewInClusterPods() (*InClusterPods, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("not running in a Kubernetes pod (KUBERNETES_SERVICE_HOST unset)")
	}
	if _, err := os.Stat(saDir + "/token"); err != nil {
		return nil, fmt.Errorf("no ServiceAccount token mounted: %w", err)
	}
	pool := x509.NewCertPool()
	if ca, err := os.ReadFile(saDir + "/ca.crt"); err == nil {
		pool.AppendCertsFromPEM(ca)
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return &InClusterPods{
		base: "https://" + host + ":" + port,
		token: func() (string, error) {
			b, err := os.ReadFile(saDir + "/token")
			return strings.TrimSpace(string(b)), err
		},
		hc: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	}, nil
}

// ListSpiloPods implements PodLister.
func (c *InClusterPods) ListSpiloPods(ctx context.Context) ([]Pod, error) {
	u := c.base + "/api/v1/pods?" + url.Values{"labelSelector": {SpiloSelector}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	tok, err := c.token()
	if err != nil {
		return nil, fmt.Errorf("read ServiceAccount token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPodListBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := string(body)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("list pods: HTTP %d: %s", resp.StatusCode, msg)
	}
	return ParsePods(body)
}
