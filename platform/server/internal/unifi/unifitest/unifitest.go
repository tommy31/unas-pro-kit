// Package unifitest stands for UniFi OS in the tests of the packages that
// send alarms: a fake Alarm Manager, and a notifier that talks to it.
package unifitest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
)

const (
	Owner   = "945b8465-0000-4000-8000-000000000001"
	OwnerID = "9549f534-0000-4000-8000-000000000002"
)

// UniFiOS stands for the Alarm Manager and for UniFi OS: it keeps the
// calls it gets, and answers as they do.
type UniFiOS struct {
	Srv    *httptest.Server
	mu     sync.Mutex
	calls  []string
	status int
	Users  string
}

// NewUniFiOS starts a UniFi OS with one owner and one admin.
func NewUniFiOS(t *testing.T) *UniFiOS {
	t.Helper()
	f := &UniFiOS{status: http.StatusOK}
	f.Users = `[{"id":"other","sso_uuid":"sso-other","isOwner":false},{"id":"` + Owner + `","sso_uuid":"` + OwnerID + `","isOwner":true}]`
	f.Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		f.mu.Lock()
		f.calls = append(f.calls, req.Method+" "+req.URL.Path+" "+req.Header.Get("X-Source")+" "+string(body))
		status, users := f.status, f.Users
		f.mu.Unlock()
		if req.Method == http.MethodGet && len(body) > 0 {
			status = http.StatusInternalServerError
		}
		w.WriteHeader(status)
		if req.URL.Path == "/api/users" {
			io.WriteString(w, users)
		}
	}))
	t.Cleanup(f.Srv.Close)
	return f
}

// Answer sets the status of the next answers.
func (f *UniFiOS) Answer(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// Asked returns the calls whose text holds part, and forgets all of them.
func (f *UniFiOS) Asked(part string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := []string{}
	for _, call := range f.calls {
		if strings.Contains(call, part) {
			found = append(found, call)
		}
	}
	f.calls = nil
	return found
}

// Notifier returns a notifier that talks to this UniFi OS.
func Notifier(t *testing.T, f *UniFiOS) *unifi.Notifier {
	t.Helper()
	n, err := unifi.NewNotifier(f.Srv.URL, f.Srv.URL, "127.0.0.1:16090", filepath.Join(t.TempDir(), unifi.MarkerFile))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// SetUsers sets the users that UniFi OS names from now on, as JSON.
func (f *UniFiOS) SetUsers(users string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Users = users
}
