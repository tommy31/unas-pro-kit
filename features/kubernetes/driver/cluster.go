package main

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
	clusterTimeout = 15 * time.Second
	// maxClusterBytes bounds the list of the PersistentVolumes of a cluster.
	maxClusterBytes = 64 << 20
)

// clusterSettings are the options that reach the API of Kubernetes. Their
// defaults are what a pod is given.
type clusterSettings struct {
	url       string
	tokenFile string
	caFile    string
}

// clusterClient reads claims and volumes in the API of Kubernetes, with the
// service account of the controller.
type clusterClient struct {
	base      string
	tokenFile string
	http      *http.Client
}

// newClusterClient builds a client that trusts only the certificate authority
// of the cluster and sends the token to an https URL only.
func newClusterClient(s clusterSettings) (*clusterClient, error) {
	base, err := url.Parse(s.url)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("-kube-url %q must look like https://kubernetes.default.svc", s.url)
	}
	pem, err := os.ReadFile(s.caFile)
	if err != nil {
		return nil, fmt.Errorf("-kube-ca-file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("-kube-ca-file %s holds no PEM certificate", s.caFile)
	}
	if _, err := readToken(s.tokenFile); err != nil {
		return nil, fmt.Errorf("-kube-token-file: %w", err)
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:     &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     60 * time.Second,
		},
		Timeout: clusterTimeout,
		// A redirect would carry the token to another address: never follow one.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &clusterClient{base: strings.TrimRight(s.url, "/"), tokenFile: s.tokenFile, http: client}, nil
}

// get reads one object or one list of the API into out. The token is read at
// each call: Kubernetes renews it.
func (c *clusterClient) get(ctx context.Context, path string, out any) error {
	token, err := readToken(c.tokenFile)
	if err != nil {
		return fmt.Errorf("Kubernetes token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return fmt.Errorf("build GET %s: %w", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxClusterBytes+1))
	if err != nil {
		return fmt.Errorf("GET %s: read answer: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: Kubernetes answered %d", path, resp.StatusCode)
	}
	if len(raw) > maxClusterBytes {
		return fmt.Errorf("GET %s: answer larger than %d bytes", path, maxClusterBytes)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("GET %s: answer is not the expected JSON: %w", path, err)
	}
	return nil
}

// claimAnnotations returns the annotations of one PersistentVolumeClaim.
func (c *clusterClient) claimAnnotations(ctx context.Context, namespace, name string) (map[string]string, error) {
	var claim struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/persistentvolumeclaims/" + url.PathEscape(name)
	if err := c.get(ctx, path, &claim); err != nil {
		return nil, err
	}
	return claim.Metadata.Annotations, nil
}

// volumesOn returns the names of the PersistentVolumes of this driver that
// point to one volume of the NAS.
func (c *clusterClient) volumesOn(ctx context.Context, handle string) ([]string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				CSI *struct {
					Driver       string `json:"driver"`
					VolumeHandle string `json:"volumeHandle"`
				} `json:"csi"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := c.get(ctx, "/api/v1/persistentvolumes", &list); err != nil {
		return nil, err
	}
	var names []string
	for _, item := range list.Items {
		if item.Spec.CSI != nil && item.Spec.CSI.Driver == driverName && item.Spec.CSI.VolumeHandle == handle {
			names = append(names, item.Metadata.Name)
		}
	}
	return names, nil
}
