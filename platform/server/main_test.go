package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unas-kitd/internal/lio"
	"unas-kitd/internal/web"
)

const (
	testUser   = "owner-id-123"
	testPool   = "11111111-2222-3333-4444-555555555555"
	testTarget = "iqn.2026-12.lan.unas:vm"
	testHost   = "iqn.2026-12.lan.example:node"
	testSerial = "c4430898-235d-4b30-94de-e84bceb2f7ef"
	imageSize  = 1 << 20
)

// fixedNow returns a constant time so that what depends on the clock is predictable.
func fixedNow() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) }

// journal collects what the service logs during a test: the lines systemd keeps on the NAS.
type journal struct {
	mu   sync.Mutex
	text bytes.Buffer
}

// Write adds what the logger sends.
func (j *journal) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.text.Write(p)
}

// String returns everything logged so far.
func (j *journal) String() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.text.String()
}

// applied counts the changes the service says it applied.
func (j *journal) applied() int { return strings.Count(j.String(), "INFO applied ") }

// captureJournal sends the log of the service to a journal until the test ends.
func captureJournal(t *testing.T) *journal {
	t.Helper()
	j, before := &journal{}, log.Writer()
	log.SetOutput(j)
	t.Cleanup(func() { log.SetOutput(before) })
	return j
}

// put writes one fake configfs attribute, creating its parent directories.
func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeLIO builds a configfs tree with one sparse LUN "vm1" exported by one
// target to one host without a session, and returns the root of the tree.
func fakeLIO(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	image := filepath.Join(t.TempDir(), "vm1.img")
	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(image, imageSize); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(root, "core", "fileio_0", "vm1")
	put(t, filepath.Join(root, "core", "fileio_0", "hba_info"), "HBA Index: 1")
	put(t, filepath.Join(store, "udev_path"), image)
	put(t, filepath.Join(store, "wwn", "vpd_unit_serial"), lio.SerialPrefix+testSerial)
	put(t, filepath.Join(store, "attrib", "emulate_write_cache"), "0")

	tpg := filepath.Join(root, "iscsi", testTarget, lio.PortalGroup)
	put(t, filepath.Join(root, "iscsi", "discovery_auth", "enforce_discovery_auth"), "0")
	put(t, filepath.Join(tpg, "enable"), "1")
	put(t, filepath.Join(tpg, "param", "TargetAlias"), "VM hosts")
	put(t, filepath.Join(tpg, "attrib", "authentication"), "0")
	put(t, filepath.Join(tpg, "auth", "userid"), lio.UnsetAuth)
	put(t, filepath.Join(tpg, "lun", "lun_0", "alua_tg_pt_gp"), "")
	put(t, filepath.Join(tpg, "acls", testHost, "tag"), "linux")
	put(t, filepath.Join(tpg, "acls", testHost, "info"), lio.NoSessionPrefix+" for Initiator Endpoint: "+testHost)
	if err := os.MkdirAll(filepath.Join(tpg, "np", "0.0.0.0:3260"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tpg, "lun", "lun_0", "ed8fd30b69")
	if err := os.Symlink("../../../../../../target/core/fileio_0/vm1", link); err != nil {
		t.Fatal(err)
	}
	return root
}

// testServer serves the API over a fake LIO tree and returns what it logs.
func testServer(t *testing.T, root string, nics func() (map[string][]net.IP, error)) (*httptest.Server, *journal) {
	t.Helper()
	out := captureJournal(t)
	a := api{readRoles: []string{"owner"}, lio: lio.Reader{Root: root}, poolID: testPool, nics: nics, extents: fileExtents}
	srv := httptest.NewServer(newServer("127.0.0.1:0", a, nil).Handler)
	t.Cleanup(srv.Close)
	return srv, out
}

// oneNIC is the interface list of the UNAS: one port with one address.
func oneNIC() (map[string][]net.IP, error) {
	return map[string][]net.IP{"enp0s2": {net.ParseIP("192.168.1.106")}}, nil
}

// do sends one call as an authenticated user and returns status and body.
func do(t *testing.T, srv *httptest.Server, method, path, body, user string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Token", "secret-session-token")
	req.Header.Set("X-UserRole", "owner")
	if user != "" {
		req.Header.Set("X-UserId", user)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, strings.TrimSpace(string(raw))
}

// errCode extracts err.code from a body in the Drive error envelope.
func errCode(t *testing.T, body string) string {
	t.Helper()
	var payload struct {
		Err struct{ Msg, Code string } `json:"err"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("body is not the error envelope: %v: %s", err, body)
	}
	return payload.Err.Code
}

// TestRunReportsListenFailure checks that a busy port stops the service with an error.
func TestRunReportsListenFailure(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	s := validSettings(t)
	s.addr = busy.Addr().String()
	if err := run(context.Background(), s); err == nil {
		t.Error("run on a busy port returned no error")
	}
}

// TestRunStopsOnCancel checks that the service starts and shuts down when its context ends.
func TestRunStopsOnCancel(t *testing.T) {
	s := validSettings(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, s) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop after cancel")
	}
}

// TestAfterEachWaitsBeforeTheFirstRun checks that the work is not done at
// once, that it then repeats, and that a failure that repeats is logged once.
func TestAfterEachWaitsBeforeTheFirstRun(t *testing.T) {
	logs := captureJournal(t)
	stopped, cancelStopped := context.WithCancel(context.Background())
	cancelStopped()
	afterEach(stopped, time.Hour, "never", func() error { t.Error("work done after the stop"); return nil })

	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	afterEach(ctx, time.Millisecond, "failing work", func() error {
		if runs++; runs == 3 {
			cancel()
		}
		return errors.New("still broken")
	})
	if runs != 3 {
		t.Errorf("%d runs, want 3", runs)
	}
	if got := strings.Count(logs.String(), "ERROR failing work: still broken"); got != 1 {
		t.Errorf("the failure is logged %d times, want once: %s", got, logs.String())
	}
}

// TestDecodeBodyAndFindSerial checks the two readings every change shares.
func TestDecodeBodyAndFindSerial(t *testing.T) {
	in, err := web.DecodeBody[lunPatch](json.RawMessage(`{"name":"db1"}`))
	if err != nil || in.Name == nil || *in.Name != "db1" {
		t.Errorf("decodeBody: %+v, %v", in, err)
	}
	var refused *web.Refusal
	if _, err := web.DecodeBody[lunPatch](json.RawMessage(`{"name":`)); !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
		t.Errorf("broken JSON: got %v, want a 400", err)
	}
	stores := []lio.Backstore{{Name: "a", Serial: "1"}, {Name: "b", Serial: "2"}}
	if b := findSerial(stores, "2"); b == nil || b.Name != "b" {
		t.Errorf("findSerial: %+v, want b", b)
	}
	if b := findSerial(stores, "3"); b != nil {
		t.Errorf("findSerial of an unknown identifier: %+v", b)
	}
}
