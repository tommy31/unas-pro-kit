package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// nasTimeout leaves room for the helper of the NAS, which may take a minute.
	nasTimeout       = 90 * time.Second
	maxResponseBytes = 1 << 20

	// Error codes of unas-kitd, and the one given to any other answer.
	codeBadRequest  = "ErrBadRequest"
	codeForbidden   = "ErrForbidden"
	codeNotFound    = "ErrNotFound"
	codeConflict    = "ErrConflict"
	codeUnavailable = "ErrUnavailable"
	codeNotTheAPI   = "ErrNotTheAPI"

	// outOfSpacePrefix starts the message of the NAS when the pool is full.
	outOfSpacePrefix = "not enough free space"
)

// volume is one LUN and its dedicated target, as the NAS describes it.
type volume struct {
	Name             string   `json:"name"`
	SizeBytes        int64    `json:"sizeBytes"`
	TargetIQN        string   `json:"targetIqn"`
	LUN              int      `json:"lun"`
	Initiators       []string `json:"initiators"`
	ActiveInitiators []string `json:"activeInitiators"`
}

// volumeSpec is the body of PUT /volumes/{name}. With a source, the volume
// starts with the data of a snapshot.
type volumeSpec struct {
	SizeBytes  int64        `json:"sizeBytes"`
	Thick      bool         `json:"thick"`
	WriteCache bool         `json:"writeCache"`
	Source     *snapshotRef `json:"source,omitempty"`
}

// snapshotRef names one snapshot of a volume on the NAS.
type snapshotRef struct {
	Volume   string `json:"volume"`
	Snapshot string `json:"snapshot"`
}

// snapshot is one snapshot the NAS took for Kubernetes.
type snapshot struct {
	Name      string    `json:"name"`
	Volume    string    `json:"volume"`
	CreatedAt time.Time `json:"createdAt"`
	SizeBytes int64     `json:"sizeBytes"`
}

// nasError is a call the NAS answered with something else than a success.
type nasError struct {
	status int
	code   string
	msg    string
}

// Error describes the refusal with its HTTP status and the message of the NAS.
func (e *nasError) Error() string {
	return fmt.Sprintf("NAS answered %d %s: %s", e.status, e.code, e.msg)
}

// nasSettings locate the API of the NAS and the credentials to call it.
type nasSettings struct {
	url        string
	tokenFile  string
	caFile     string
	serverName string
}

// nasClient calls the volume API of unas-kitd.
type nasClient struct {
	base      string
	tokenFile string
	http      *http.Client
}

// newNASClient builds a client that trusts only the given certificate
// authority and refuses to send the token anywhere but to an https URL.
func newNASClient(s nasSettings) (*nasClient, error) {
	base, err := url.Parse(s.url)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("-nas-url %q must look like https://192.168.1.106/unas-iscsi/csi/v1", s.url)
	}
	pem, err := os.ReadFile(s.caFile)
	if err != nil {
		return nil, fmt.Errorf("-nas-ca-file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("-nas-ca-file %s holds no PEM certificate", s.caFile)
	}
	if _, err := readToken(s.tokenFile); err != nil {
		return nil, fmt.Errorf("-nas-token-file: %w", err)
	}
	transport := &http.Transport{
		TLSClientConfig:     &tls.Config{RootCAs: roots, ServerName: s.serverName, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     60 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   nasTimeout,
		// A redirect would carry the token to another address: never follow one.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &nasClient{base: strings.TrimRight(s.url, "/"), tokenFile: s.tokenFile, http: client}, nil
}

// readToken returns the bearer token. It is read at each call so that a
// rotated secret is picked up without a restart.
func readToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return token, nil
}

// volumePath is the address of one volume in the API.
func volumePath(name string) string {
	return "/volumes/" + url.PathEscape(name)
}

// initiatorPath is the address of one host allowed on a volume.
func initiatorPath(name, iqn string) string {
	return volumePath(name) + "/initiators/" + url.PathEscape(iqn)
}

// createVolume asks for a LUN and its target. Asking again with the same size
// returns the existing volume.
func (c *nasClient) createVolume(ctx context.Context, name string, spec volumeSpec) (volume, error) {
	return c.call(ctx, http.MethodPut, volumePath(name), spec)
}

// getVolume describes one volume.
func (c *nasClient) getVolume(ctx context.Context, name string) (volume, error) {
	return c.call(ctx, http.MethodGet, volumePath(name), nil)
}

// deleteVolume removes a volume, its target and its image file.
func (c *nasClient) deleteVolume(ctx context.Context, name string) error {
	_, err := c.call(ctx, http.MethodDelete, volumePath(name), nil)
	return err
}

// addInitiator allows one host on the target of a volume.
func (c *nasClient) addInitiator(ctx context.Context, name, iqn string) (volume, error) {
	return c.call(ctx, http.MethodPut, initiatorPath(name, iqn), nil)
}

// removeInitiator withdraws one host from the target of a volume.
func (c *nasClient) removeInitiator(ctx context.Context, name, iqn string) error {
	_, err := c.call(ctx, http.MethodDelete, initiatorPath(name, iqn), nil)
	return err
}

// snapshotPath is the address of one snapshot of a volume in the API.
func snapshotPath(ref snapshotRef) string {
	return volumePath(ref.Volume) + "/snapshots/" + url.PathEscape(ref.Snapshot)
}

// createSnapshot asks for a snapshot of a volume. Asking again under the
// same name returns the snapshot already taken.
func (c *nasClient) createSnapshot(ctx context.Context, ref snapshotRef) (snapshot, error) {
	var snap snapshot
	err := c.send(ctx, http.MethodPut, snapshotPath(ref), nil, &snap)
	return snap, err
}

// deleteSnapshot removes a snapshot that Kubernetes took.
func (c *nasClient) deleteSnapshot(ctx context.Context, ref snapshotRef) error {
	return c.send(ctx, http.MethodDelete, snapshotPath(ref), nil, &struct{}{})
}

// call sends one authenticated request and decodes the volume it answers.
func (c *nasClient) call(ctx context.Context, method, path string, body any) (volume, error) {
	var vol volume
	err := c.send(ctx, method, path, body, &vol)
	return vol, err
}

// send sends one authenticated request and decodes its answer into out.
func (c *nasClient) send(ctx context.Context, method, path string, body, out any) error {
	req, err := c.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("%s %s: read answer: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return refusal(resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: answer is not the expected JSON: %w", method, path, err)
	}
	return nil
}

// request builds one call with the bearer token and, when given, a JSON body.
func (c *nasClient) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	token, err := readToken(c.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("NAS token: %w", err)
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode %s %s: %w", method, path, err)
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, payload)
	if err != nil {
		return nil, fmt.Errorf("build %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// refusal reads the error envelope of the NAS. An answer without one, such as
// the 404 page of nginx, gets its own code: it must never be taken for a
// "volume not found" of unas-kitd, which the driver treats as a success.
func refusal(status int, raw []byte) *nasError {
	var envelope struct {
		Err struct {
			Code string `json:"code"`
			Msg  string `json:"msg"`
		} `json:"err"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Err.Code == "" {
		return &nasError{status: status, code: codeNotTheAPI, msg: "the answer is not an error of unas-kitd: check -nas-url and the nginx rule of the NAS"}
	}
	return &nasError{status: status, code: envelope.Err.Code, msg: envelope.Err.Msg}
}

// nasCodeIs reports whether err is a refusal of the NAS with this error code.
func nasCodeIs(err error, code string) bool {
	var refused *nasError
	return errors.As(err, &refused) && refused.code == code
}
