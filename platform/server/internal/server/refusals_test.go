package server

import (
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// TestCallsAreRefused checks the calls the service rejects before it looks at them.
func TestCallsAreRefused(t *testing.T) {
	cases := []struct {
		name, method, path, body, user string
		status                         int
		code                           string
	}{
		{"no user", http.MethodGet, "/api/v2/iscsi/luns", "", "", http.StatusForbidden, "ErrForbidden"},
		{"method", http.MethodPut, "/api/v2/iscsi/luns", `{}`, testkit.User, http.StatusMethodNotAllowed, "ErrMethodNotAllowed"},
	}
	for _, c := range cases {
		srv, out := testServer(t, testkit.FakeLIO(t), oneNIC)
		status, body := do(t, srv, c.method, c.path, c.body, c.user)
		if status != c.status || testkit.ErrCode(t, body) != c.code {
			t.Errorf("%s: got %d %s, want %d %s", c.name, status, body, c.status, c.code)
		}
		if strings.Contains(out.String(), "unknown call") {
			t.Errorf("%s: refused call was logged as an unknown call: %s", c.name, out.String())
		}
	}
}

// TestUnknownCallsAnswer501AndKeepNoBody checks that a call the service does not know is refused, and
// that the journal keeps its method and path only: no body, no header.
func TestUnknownCallsAnswer501AndKeepNoBody(t *testing.T) {
	srv, out := testServer(t, testkit.FakeLIO(t), oneNIC)
	for _, body := range []string{`{"name":"vm2","quota":10}`, `{"name":`} {
		status, answer := do(t, srv, http.MethodPost, "/api/v2/iscsi/luns", body, testkit.User)
		if status != http.StatusNotImplemented || testkit.ErrCode(t, answer) != "ErrNotImplemented" {
			t.Fatalf("POST %s: got %d %s, want 501 ErrNotImplemented", body, status, answer)
		}
	}
	if status, _ := do(t, srv, http.MethodDelete, "/api/v2/iscsi/luns/"+testkit.Serial, "", testkit.User); status != http.StatusNotImplemented {
		t.Fatalf("DELETE got %d, want 501", status)
	}
	logged := out.String()
	if strings.Count(logged, `level=INFO msg="unknown call" method=POST path=/api/v2/iscsi/luns`+"\n") != 2 || !strings.Contains(logged, `msg="unknown call" method=DELETE`) {
		t.Errorf("the journal must name the three calls: %s", logged)
	}
	for _, private := range []string{"vm2", "secret-session-token", testkit.User} {
		if strings.Contains(logged, private) {
			t.Errorf("%q was logged: %s", private, logged)
		}
	}
}

// TestListsAnswer500WhenStateIsUnreadable checks that read failures are not hidden.
func TestListsAnswer500WhenStateIsUnreadable(t *testing.T) {
	failingNICs := func() (map[string][]net.IP, error) { return nil, errors.New("netlink refused") }
	noTargets := testkit.FakeLIO(t)
	os.RemoveAll(filepath.Join(noTargets, "iscsi"))
	noSerial := testkit.FakeLIO(t)
	os.Remove(filepath.Join(noSerial, "core", "fileio_0", "vm1", "wwn", "vpd_unit_serial"))
	cases := []struct {
		name, root, path string
		nics             func() (map[string][]net.IP, error)
	}{
		{"luns without backstores", noSerial, "/api/v2/iscsi/luns", oneNIC},
		{"luns without targets", noTargets, "/api/v2/iscsi/luns", oneNIC},
		{"host groups without targets", noTargets, "/api/v2/iscsi/host-groups", oneNIC},
		{"host groups without interfaces", testkit.FakeLIO(t), "/api/v2/iscsi/host-groups", failingNICs},
	}
	for _, c := range cases {
		srv, _ := testServer(t, c.root, c.nics)
		status, body := do(t, srv, http.MethodGet, c.path, "", testkit.User)
		if status != http.StatusInternalServerError || testkit.ErrCode(t, body) != "ErrInternal" {
			t.Errorf("%s: got %d %s, want 500 ErrInternal", c.name, status, body)
		}
	}
}

// TestChangesNeedRoleAndCSRFToken checks who may change LIO.
func TestChangesNeedRoleAndCSRFToken(t *testing.T) {
	cases := map[string]map[string]string{
		"other role":       {"X-UserRole": "viewer"},
		"no CSRF sent":     {"X-Provided-Csrf-Token": ""},
		"wrong CSRF":       {"X-Provided-Csrf-Token": "guess"},
		"no CSRF to match": {"X-Expected-Csrf-Token": "", "X-Provided-Csrf-Token": ""},
	}
	for name, headers := range cases {
		s := newWriteSetup(t)
		status, answer := s.send(t, http.MethodPost, "luns", lunBody, headers)
		if status != http.StatusForbidden || len(s.lio.Ops) != 0 || s.journal.Applied() != 0 {
			t.Errorf("%s: got %d %s, sent %v, want 403 and nothing sent", name, status, answer, s.lio.Ops)
		}
	}
}

// TestUnknownCallsAreRefusedByAWritingService checks that a call outside the API is refused, and named in the journal without its body.
func TestUnknownCallsAreRefusedByAWritingService(t *testing.T) {
	s := newWriteSetup(t)
	status, _ := s.send(t, http.MethodPost, "luns/"+testkit.Serial+"/snapshots", `{"name":"s1"}`, nil)
	if logged := s.journal.String(); status != http.StatusNotImplemented || !strings.Contains(logged, `msg="unknown call" method=POST`) || strings.Contains(logged, "s1") {
		t.Errorf("got %d, journal %s, want 501 and the call named without its body", status, logged)
	}
}
