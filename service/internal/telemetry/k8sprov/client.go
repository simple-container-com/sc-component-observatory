// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package k8sprov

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
	"strings"
	"time"
)

const (
	saDir       = "/var/run/secrets/kubernetes.io/serviceaccount"
	maxBodySize = 16 << 20
)

// kubeAPI is the slice of the Kubernetes API this provider reads. Plain REST
// rather than client-go: four GET routes do not justify the dependency tree.
type kubeAPI interface {
	ListPods(ctx context.Context, namespace, selector string) ([]pod, error)
	PodLog(ctx context.Context, namespace, pod, container string, since time.Time, tail int) (string, error)
	PodMetrics(ctx context.Context, namespace, selector string) ([]podMetrics, error)
	ListDeployments(ctx context.Context, namespace, selector string) ([]deployment, error)
}

type pod struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Containers []struct {
			Name string `json:"name"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		ContainerStatuses []struct {
			RestartCount int `json:"restartCount"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

type podMetrics struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Timestamp  time.Time `json:"timestamp"`
	Containers []struct {
		Name  string            `json:"name"`
		Usage map[string]string `json:"usage"`
	} `json:"containers"`
}

type deployment struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
		Template struct {
			Spec struct {
				Containers []struct {
					Image     string `json:"image"`
					Resources struct {
						Limits map[string]string `json:"limits"`
					} `json:"resources"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ReadyReplicas int `json:"readyReplicas"`
	} `json:"status"`
}

// httpError carries the status so the provider can tell "forbidden" from
// "not installed".
type httpError struct {
	Status int
	Path   string
	Body   string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("kubernetes API %s: HTTP %d: %s", e.Path, e.Status, e.Body)
}

func (e *httpError) HTTPCode() int { return e.Status }

type restClient struct {
	base  string
	token func() (string, error)
	hc    *http.Client
}

// newInClusterClient reads the pod's own ServiceAccount. The token file is
// re-read per request: projected tokens rotate.
func newInClusterClient() (*restClient, error) {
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
	return &restClient{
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

func (c *restClient) get(ctx context.Context, path string, q url.Values, out any) error {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	tok, err := c.token()
	if err != nil {
		return fmt.Errorf("read ServiceAccount token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		msg := string(body)
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return &httpError{Status: resp.StatusCode, Path: path, Body: msg}
	}
	if s, ok := out.(*string); ok {
		*s = string(body)
		return nil
	}
	return json.Unmarshal(body, out)
}

func (c *restClient) ListPods(ctx context.Context, ns, selector string) ([]pod, error) {
	var l struct {
		Items []pod `json:"items"`
	}
	err := c.get(ctx, "/api/v1/namespaces/"+url.PathEscape(ns)+"/pods", url.Values{"labelSelector": {selector}}, &l)
	return l.Items, err
}

func (c *restClient) PodLog(ctx context.Context, ns, name, container string, since time.Time, tail int) (string, error) {
	q := url.Values{
		"container":  {container},
		"timestamps": {"true"},
		"sinceTime":  {since.UTC().Format(time.RFC3339Nano)},
		"tailLines":  {fmt.Sprint(tail)},
	}
	var s string
	err := c.get(ctx, "/api/v1/namespaces/"+url.PathEscape(ns)+"/pods/"+url.PathEscape(name)+"/log", q, &s)
	return s, err
}

func (c *restClient) PodMetrics(ctx context.Context, ns, selector string) ([]podMetrics, error) {
	var l struct {
		Items []podMetrics `json:"items"`
	}
	err := c.get(ctx, "/apis/metrics.k8s.io/v1beta1/namespaces/"+url.PathEscape(ns)+"/pods", url.Values{"labelSelector": {selector}}, &l)
	return l.Items, err
}

func (c *restClient) ListDeployments(ctx context.Context, ns, selector string) ([]deployment, error) {
	var l struct {
		Items []deployment `json:"items"`
	}
	err := c.get(ctx, "/apis/apps/v1/namespaces/"+url.PathEscape(ns)+"/deployments", url.Values{"labelSelector": {selector}}, &l)
	return l.Items, err
}
