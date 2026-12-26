package iscsi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unas-kitd/internal/health"
	"unas-kitd/internal/lio"
	"unas-kitd/internal/storage"
	"unas-kitd/internal/testkit"
	"unas-kitd/internal/unifi"
	"unas-kitd/internal/unifi/unifitest"
	"unas-kitd/internal/web"
)

// testServer serves the API over a fake LIO tree and returns what it logs.
func testServer(t *testing.T, root string, nics func() (map[string][]net.IP, error)) (*httptest.Server, *testkit.Journal) {
	t.Helper()
	out := testkit.CaptureJournal(t)
	a := api{readRoles: []string{"owner"}, lio: lio.Reader{Root: root}, poolID: testkit.Pool, nics: nics, extents: storage.FileExtents}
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

// TestRunReportsListenFailure checks that a busy port stops the service with an error.
func TestRunReportsListenFailure(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	s := validSettings(t)
	s.Addr = busy.Addr().String()
	if err := Run(context.Background(), s); err == nil {
		t.Error("run on a busy port returned no error")
	}
}

// TestRunStopsOnCancel checks that the service starts and shuts down when its context ends.
func TestRunStopsOnCancel(t *testing.T) {
	s := validSettings(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, s) }()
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
	logs := testkit.CaptureJournal(t)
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

// TestServiceServesWhatTheOtherPackagesAnswer checks the wiring: the health
// of the kit is a route of Drive, the S3 page exists only when the service
// writes, and the callback of the Alarm Manager is reached without a user
// of UniFi OS.
func TestServiceServesWhatTheOtherPackagesAnswer(t *testing.T) {
	testkit.CaptureJournal(t)
	s := newWriteSetup(t)
	s.wr.alarms = unifitest.Notifier(t, unifitest.NewUniFiOS(t))
	s.wr.read.health = Config{KitDir: t.TempDir(), ConfigFS: s.wr.read.lio.Root, LunDir: s.wr.lunDir}.Health()
	srv := httptest.NewServer(newServer("127.0.0.1:0", s.wr.read, s.wr).Handler)
	defer srv.Close()
	if status, got := do(t, srv, http.MethodGet, health.Route, "", testkit.User); status != http.StatusOK || !strings.Contains(got, `"checks":[`) {
		t.Errorf("health: got %d %s, want the checks", status, got)
	}
	if status, got := do(t, srv, http.MethodGet, web.APIPrefix+"ext/s3/status", "", testkit.User); status != http.StatusOK {
		t.Errorf("S3 page of a service that writes: got %d %s, want its status", status, got)
	}
	readOnly := httptest.NewServer(newServer("127.0.0.1:0", s.wr.read, nil).Handler)
	defer readOnly.Close()
	if status, got := do(t, readOnly, http.MethodGet, web.APIPrefix+"ext/s3/status", "", testkit.User); status != http.StatusNotImplemented {
		t.Errorf("S3 page of a read-only service: got %d %s, want 501", status, got)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+unifi.NotifyPath, strings.NewReader("{}"))
	req.Header.Set(unifi.TokenHeader, "wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("callback with a wrong token and no user: got %d, want the 403 of the notifier", resp.StatusCode)
	}
}
