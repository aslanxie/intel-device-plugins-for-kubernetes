// Copyright 2026 Intel Corporation. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const (
	defaultSATokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	defaultSACAPath    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	kubeletTokenEnvVar = "KUBELET_TOKEN"
	nodeIPEnvVar       = "NODE_IP"
	defaultKubeletPort = "10250"
	defaultHTTPTimeout = 10 * time.Second
)

type kubeletPodFetcher interface {
	GetPodByUID(ctx context.Context, uid string) (*corev1.Pod, error)
}

// kubeletClient queries the node-local kubelet GET https://<nodeIP>:10250/pods endpoint
// with KUBELET_TOKEN, falling back to the mounted ServiceAccount token.
type kubeletClient struct {
	podsURL    string
	tokenFile  string
	httpClient *http.Client
}

// newKubeletClient verifies the kubelet serving certificate against caFile, or the cluster CA
// when caFile is empty (kubelet serving certs from serverTLSBootstrap); insecureTLS skips it.
func newKubeletClient(podsURL, caFile string, insecureTLS bool) (*kubeletClient, error) {
	resolvedURL := strings.TrimSpace(podsURL)
	if resolvedURL == "" {
		host := strings.TrimSpace(os.Getenv(nodeIPEnvVar))
		if host == "" {
			return nil, fmt.Errorf("%s env var is not set (use the downward API status.hostIP) and -kubelet-pods-url is empty", nodeIPEnvVar)
		}
		resolvedURL = fmt.Sprintf("https://%s/pods", net.JoinHostPort(host, defaultKubeletPort))
	}

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if insecureTLS {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // explicit opt-in for kubelets with self-signed serving certs
	} else {
		if caFile == "" {
			caFile = defaultSACAPath
		}
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read kubelet CA file %q: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("failed to parse PEM certs from kubelet CA file %q", caFile)
		}
		tlsCfg.RootCAs = pool
	}

	return &kubeletClient{
		podsURL:   resolvedURL,
		tokenFile: defaultSATokenPath,
		httpClient: &http.Client{
			Timeout:   defaultHTTPTimeout,
			Transport: &http.Transport{TLSClientConfig: tlsCfg},
		},
	}, nil
}

func (c *kubeletClient) bearerToken() (string, error) {
	if tok := strings.TrimSpace(os.Getenv(kubeletTokenEnvVar)); tok != "" {
		return tok, nil
	}
	// Re-read on every call: the projected ServiceAccount token is rotated by kubelet.
	data, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return "", fmt.Errorf("neither %s env var nor serviceaccount token %s is readable: %w",
			kubeletTokenEnvVar, c.tokenFile, err)
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", fmt.Errorf("serviceaccount token file %s is empty", c.tokenFile)
	}
	return tok, nil
}

func (c *kubeletClient) GetPodByUID(ctx context.Context, uid string) (*corev1.Pod, error) {
	targetUID := strings.ToLower(strings.TrimSpace(uid))
	if targetUID == "" {
		return nil, fmt.Errorf("empty pod UID")
	}

	tok, err := c.bearerToken()
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.podsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to construct kubelet /pods request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kubelet GET %s failed: %w", c.podsURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("failed to read kubelet %s response: %w", c.podsURL, err)
	}
	if resp.StatusCode != http.StatusOK {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 256 {
			snippet = snippet[:256]
		}
		return nil, fmt.Errorf("kubelet GET %s returned HTTP %d: %s", c.podsURL, resp.StatusCode, snippet)
	}

	var podList corev1.PodList
	if err := json.Unmarshal(body, &podList); err != nil {
		return nil, fmt.Errorf("failed to decode kubelet /pods PodList JSON: %w", err)
	}

	for i := range podList.Items {
		if strings.ToLower(string(podList.Items[i].UID)) == targetUID {
			pod := podList.Items[i]
			return &pod, nil
		}
	}

	return nil, fmt.Errorf("pod UID %q not found in local kubelet %s (%d pods returned)", targetUID, c.podsURL, len(podList.Items))
}
