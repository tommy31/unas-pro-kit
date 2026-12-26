package iscsi

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/config"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// What the tests give the CSI API of a service they start.
const (
	csiToken  = "0123456789abcdef0123456789abcdef"
	csiBase   = "iqn.2026-12.lan.unas"
	csiVolume = "pvc-0a1b2c3d"
	csiPrefix = "/csi/v1/"
)

// csiSettings returns settings with the CSI API on a free port and no Drive write role.
func csiSettings(t *testing.T) config.Config {
	t.Helper()
	s := validSettings(t)
	s.Helper = filepath.Join(t.TempDir(), "lio_apply.py")
	testkit.Put(t, s.Helper, "")
	s.CSIToken = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(s.CSIToken, []byte(csiToken), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.CSIAddr, s.LunDir, s.CSIIQNBase = listener.Addr().String(), t.TempDir(), csiBase
	listener.Close()
	return s
}

// TestRunWithCSIChecksItsSettings checks every CSI setting the service refuses to start with.
func TestRunWithCSIChecksItsSettings(t *testing.T) {
	for name, breakSettings := range map[string]func(s *config.Config){
		"not loopback":     func(s *config.Config) { s.CSIAddr = "0.0.0.0:16091" },
		"no token file":    func(s *config.Config) { s.CSIToken = "" },
		"bad IQN base":     func(s *config.Config) { s.CSIIQNBase = "unas" },
		"no LUN directory": func(s *config.Config) { s.LunDir = s.Helper },
		"no helper":        func(s *config.Config) { s.Helper = s.LunDir },
	} {
		s := csiSettings(t)
		breakSettings(&s)
		if err := Run(context.Background(), s); err == nil {
			t.Errorf("%s: run returned no error", name)
		}
	}
}

// TestRunServesCSIWithoutDriveWrites checks that the CSI API works while Drive stays read-only, then stops on cancel.
func TestRunServesCSIWithoutDriveWrites(t *testing.T) {
	s := csiSettings(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, s) }()
	var status int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+s.CSIAddr+csiPrefix+"volumes/"+csiVolume, nil)
		req.Header.Set("Authorization", "Bearer "+csiToken)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			status = resp.StatusCode
			resp.Body.Close()
			break
		}
	}
	if status != http.StatusNotFound {
		t.Errorf("CSI API: got %d, want 404 for a missing volume", status)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop after cancel")
	}
}

// TestDriveStaysReadOnlyWhenOnlyCSIWrites checks that a writer built for CSI opens no Drive change.
func TestDriveStaysReadOnlyWhenOnlyCSIWrites(t *testing.T) {
	s := newWriteSetup(t)
	s.wr.roles = config.Roles("")
	srv := httptest.NewServer(newServer("127.0.0.1:0", serviceOf(s.wr.read, s.wr)).Handler)
	defer srv.Close()
	req, err := http.NewRequest(http.MethodPost, srv.URL+web.APIPrefix+"luns", strings.NewReader(lunBody))
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"X-UserId": testkit.User, "X-UserRole": "owner", "X-Expected-Csrf-Token": csrfToken, "X-Provided-Csrf-Token": csrfToken} {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented || len(s.lio.Ops) != 0 {
		t.Errorf("got %d, sent %v, want 501 and nothing sent", resp.StatusCode, s.lio.Ops)
	}
}
