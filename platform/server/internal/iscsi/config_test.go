package iscsi

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// validSettings returns settings the service accepts, on a free port.
func validSettings(t *testing.T) Config {
	t.Helper()
	return Config{
		Addr:     "127.0.0.1:0",
		ConfigFS: testkit.FakeLIO(t), PoolID: testkit.Pool, ReadRoles: "owner",
	}
}

// TestLoopbackAddr checks that only loopback IP addresses are accepted.
func TestLoopbackAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:16090": true, "[::1]:16090": true, "0.0.0.0:16090": false,
		"192.168.1.106:16090": false, "localhost:16090": false, "no-port": false,
	}
	for addr, ok := range cases {
		if err := loopbackAddr(addr); (err == nil) != ok {
			t.Errorf("loopbackAddr(%q) error = %v, want ok = %v", addr, err, ok)
		}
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
	cases := map[string]func(s *Config){
		"not loopback":            func(s *Config) { s.Addr = "0.0.0.0:16090" },
		"no reader role":          func(s *Config) { s.ReadRoles = "" },
		"writer that cannot read": func(s *Config) { s.WriteRoles = "admin" },
		"pool id not a UUID":      func(s *Config) { s.PoolID = "../etc" },
		"configfs missing":        func(s *Config) { s.ConfigFS = filepath.Join(file, "missing") },
		"configfs not a dir":      func(s *Config) { s.ConfigFS = file },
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
	for name, breakSettings := range map[string]func(s *Config){
		"no LUN directory": func(s *Config) { s.LunDir = file },
		"no helper":        func(s *Config) { s.Helper = s.LunDir },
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

// TestHealthOfTheSettings checks the places the service reads on a real NAS.
func TestHealthOfTheSettings(t *testing.T) {
	s := validSettings(t)
	s.KitDir, s.LunDir = "/persistent/unas-kit", "/mnt/iscsi"
	h := s.Health()
	if h.Paths.Modules != "/persistent/unas-kit/modules" || h.Paths.Seen != "/persistent/unas-kit/ui/versions.json" || h.LunDir != "/mnt/iscsi" || h.Configfs != s.ConfigFS {
		t.Errorf("got %+v", h)
	}
}
