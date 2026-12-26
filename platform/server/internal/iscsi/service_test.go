package iscsi

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/config"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/health"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi/unifitest"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// testServer serves the API over a fake LIO tree and returns what it logs.
func testServer(t *testing.T, root string, nics func() (map[string][]net.IP, error)) (*httptest.Server, *testkit.Journal) {
	t.Helper()
	out := testkit.CaptureJournal(t)
	a := api{lio: lio.Reader{Root: root}, poolID: testkit.Pool, nics: nics, extents: storage.FileExtents}
	srv := httptest.NewServer(newServer("127.0.0.1:0", serviceOf(a, nil)).Handler)
	t.Cleanup(srv.Close)
	return srv, out
}

// serviceOf returns the service of a test: these lists, this writer or none, and the owner as reader.
func serviceOf(read api, wr *writer) service {
	return service{read: read, wr: wr, readRoles: []string{"owner"}}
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
	if got := strings.Count(logs.String(), `level=ERROR msg="background work failed" work="failing work" err="still broken"`); got != 1 {
		t.Errorf("the failure is logged %d times, want once: %s", got, logs.String())
	}
}

// TestServiceServesWhatTheOtherPackagesAnswer checks the wiring: the health
// of the kit is a route of Drive, the S3 page exists only when the service
// writes, and the callback of the Alarm Manager is reached without a user
// of UniFi OS.
func TestServiceServesWhatTheOtherPackagesAnswer(t *testing.T) {
	testkit.CaptureJournal(t)
	s := newWriteSetup(t)
	svc := serviceOf(s.wr.read, s.wr)
	svc.alarms = unifitest.Notifier(t, unifitest.NewUniFiOS(t))
	svc.health = health.OfNAS(t.TempDir(), s.wr.lio.Root, s.wr.lunDir)
	srv := httptest.NewServer(newServer("127.0.0.1:0", svc).Handler)
	defer srv.Close()
	if status, got := do(t, srv, http.MethodGet, health.Route, "", testkit.User); status != http.StatusOK || !strings.Contains(got, `"checks":[`) {
		t.Errorf("health: got %d %s, want the checks", status, got)
	}
	if status, got := do(t, srv, http.MethodGet, web.APIPrefix+"ext/s3/status", "", testkit.User); status != http.StatusOK {
		t.Errorf("S3 page of a service that writes: got %d %s, want its status", status, got)
	}
	readOnly := httptest.NewServer(newServer("127.0.0.1:0", serviceOf(s.wr.read, nil)).Handler)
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

// validSettings returns settings the service accepts, on a free port.
func validSettings(t *testing.T) config.Config {
	t.Helper()
	return config.Config{
		Addr:     "127.0.0.1:0",
		ConfigFS: testkit.FakeLIO(t), PoolID: testkit.Pool, ReadRoles: "owner", SpaceWarn: 15, SpaceBlock: 10,
	}
}

// TestRefusesRolesThatMayNotRead checks that only a reader role gets an answer, and that a refused call changes nothing.
func TestRefusesRolesThatMayNotRead(t *testing.T) {
	srv, logged := testServer(t, testkit.FakeLIO(t), oneNIC)
	paths := []string{"luns", "host-groups", "host-groups/unknown/chap", "luns/unknown/snapshots", "not-a-route"}
	for _, role := range []string{"viewer", "admin", ""} {
		for _, path := range paths {
			req, err := http.NewRequest(http.MethodGet, srv.URL+web.APIPrefix+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-UserId", "user-1")
			req.Header.Set("X-UserRole", role)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("role %q on %s: got %d, want 403", role, path, resp.StatusCode)
			}
		}
	}
	if logged.Applied() != 0 {
		t.Errorf("refused calls were applied: %s", logged)
	}
	if status, _ := do(t, srv, http.MethodGet, web.APIPrefix+"luns", "", "user-1"); status != http.StatusOK {
		t.Errorf("reader role: got %d, want 200", status)
	}
}

// TestRunRejectsBadSettings checks every setting the service refuses to start with.
func TestRunRejectsBadSettings(t *testing.T) {
	file := filepath.Join(t.TempDir(), "plain-file")
	testkit.Put(t, file, "x")
	cases := map[string]func(s *config.Config){
		"not loopback":            func(s *config.Config) { s.Addr = "0.0.0.0:16090" },
		"no reader role":          func(s *config.Config) { s.ReadRoles = "" },
		"writer that cannot read": func(s *config.Config) { s.WriteRoles = "admin" },
		"pool id not a UUID":      func(s *config.Config) { s.PoolID = "../etc" },
		"configfs missing":        func(s *config.Config) { s.ConfigFS = filepath.Join(file, "missing") },
		"configfs not a dir":      func(s *config.Config) { s.ConfigFS = file },
	}
	for name, breakSettings := range cases {
		s := validSettings(t)
		breakSettings(&s)
		if err := Run(context.Background(), s); err == nil {
			t.Errorf("%s: run returned no error", name)
		}
	}
}

// TestRunWithWritesChecksItsSettings checks the settings needed once writes are enabled.
func TestRunWithWritesChecksItsSettings(t *testing.T) {
	file := filepath.Join(t.TempDir(), "lio_apply.py")
	testkit.Put(t, file, "")
	base := validSettings(t)
	base.WriteRoles, base.LunDir, base.Helper = "owner", t.TempDir(), file
	for name, breakSettings := range map[string]func(s *config.Config){
		"no LUN directory": func(s *config.Config) { s.LunDir = file },
		"no helper":        func(s *config.Config) { s.Helper = s.LunDir },
	} {
		s := base
		breakSettings(&s)
		if err := Run(context.Background(), s); err == nil {
			t.Errorf("%s: run returned no error", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, base) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run with writes: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop after cancel")
	}
}

// TestSchedulesNeedWrites checks that a service that applies no change has no schedule to show.
func TestSchedulesNeedWrites(t *testing.T) {
	srv, _ := testServer(t, testkit.FakeLIO(t), oneNIC)
	if status, _ := do(t, srv, http.MethodGet, web.APIPrefix+"ext/luns/"+testkit.Serial+"/snapshot-schedule", "", testkit.User); status != http.StatusNotImplemented {
		t.Errorf("got %d, want 501", status)
	}
	if status, _ := do(t, srv, http.MethodPost, web.APIPrefix+"ext/luns/"+testkit.Serial+"/snapshots", "", testkit.User); status != http.StatusNotImplemented {
		t.Errorf("snapshot without writes: got %d, want 501", status)
	}
}

// TestScheduledSnapshotsAreTakenByTheLoop checks that the loop of the service
// follows the schedules, and stops when the service does.
func TestScheduledSnapshotsAreTakenByTheLoop(t *testing.T) {
	s := newWriteSetup(t)
	if status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	if status, answer := s.send(t, http.MethodPatch, "ext/luns/serial-db1/snapshot-schedule", `{"enabled":true,"frequency":"hourly","minute":0,"keep":2}`, nil); status != http.StatusOK {
		t.Fatalf("set: %d %s", status, answer)
	}
	s.wr.now = func() time.Time { return testkit.FixedNow().Add(time.Hour) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		afterEach(ctx, 5*time.Millisecond, "scheduled snapshots", s.wr.snapshots.TakeDue)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, answer := s.send(t, http.MethodGet, "ext/luns/serial-db1/snapshots", "", nil)
		if strings.Contains(answer, "20261224T130000Z-auto") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no scheduled snapshot within 5 s: %s", answer)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop when cancelled")
	}
}

// TestBackupTasksAreOffWithoutSharedDrives checks that a service started
// without the directory of the shared drives answers 501.
func TestBackupTasksAreOffWithoutSharedDrives(t *testing.T) {
	s := newWriteSetup(t)
	if status, _ := s.send(t, http.MethodGet, "ext/backup-tasks", "", nil); status != http.StatusNotImplemented {
		t.Errorf("got %d, want 501", status)
	}
}
