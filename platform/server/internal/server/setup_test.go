package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/config"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	csrfToken   = "csrf-abc"
	lunBody     = `{"name":"db1","storagePoolId":"` + testkit.Pool + `","quota":1,"provisionType":"thin","dataSync":"disabled","recordSize":"64K","compressionLevel":"default","hostGroupIds":[]}`
	groupBody   = `{"name":"Lab","targetIqn":"iqn.2026-12.lan.unas:lab","lunIds":["` + testkit.Serial + `"],"interfaces":[{"interfaceName":"enp0s2"}],"hostInitiators":[{"iqn":"iqn.2026-12.lan.lab:h1","os":"linux"}],"enabled":true}`
	groupTarget = "iqn.2026-12.lan.unas:lab"
)

// writeSetup is a service with writes enabled over a fake LIO tree.
type writeSetup struct {
	srv     *httptest.Server
	lio     *testkit.Changer
	lunDir  string
	journal *testkit.Journal
	svc     service
	volume  *testkit.Volume
	// at is the time of the service; a test moves it.
	at *time.Time
}

// writeSettings returns the settings of a service that accepts changes
// from the owner role, with its LUN images and shared drives in new directories.
func writeSettings(t *testing.T) config.Config {
	t.Helper()
	return config.Config{PoolID: testkit.Pool, ReadRoles: "owner", WriteRoles: "owner", LunDir: t.TempDir(), SharesDir: t.TempDir()}
}

// newWriteSetup starts a service that accepts changes from the owner role.
func newWriteSetup(t *testing.T) writeSetup {
	t.Helper()
	return setupOf(t, writeSettings(t))
}

// setupOf starts the service of these settings on a fake LIO tree, a fake
// volume and a clock that stands still.
func setupOf(t *testing.T, c config.Config) writeSetup {
	t.Helper()
	root, at := testkit.FakeLIO(t), testkit.FixedNow()
	s := writeSetup{lio: &testkit.Changer{T: t, Root: root}, lunDir: c.LunDir, journal: testkit.CaptureJournal(t), volume: testkit.NewVolume(), at: &at}
	s.svc = newService(context.Background(), c, platform{
		lio: lio.NewStore(lio.Reader{Root: root}, s.lio), volume: s.volume, notify: silent{},
		now: func() time.Time { return *s.at }, nics: oneNIC, extents: storage.FileExtents,
	})
	s.srv = httptest.NewServer(s.svc.handler())
	t.Cleanup(s.srv.Close)
	return s
}

// send sends a change as the owner with a valid CSRF token, unless headers say otherwise.
func (s writeSetup) send(t *testing.T, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.srv.URL+web.DrivePrefix+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]string{"X-UserId": testkit.User, "X-UserRole": "owner", "X-Expected-Csrf-Token": csrfToken, "X-Provided-Csrf-Token": csrfToken}
	for key, value := range headers {
		all[key] = value
	}
	for key, value := range all {
		req.Header.Set(key, value)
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

// TestFailuresAreNotHidden checks the 500 answers of each change when LIO or the body fails.
func TestFailuresAreNotHidden(t *testing.T) {
	cases := []struct{ name, method, path, body, fail string }{
		{"target refused", http.MethodPost, "host-groups", groupBody, "create_target"},
		{"target removal refused", http.MethodDelete, "host-groups/" + hostgroup.ID(testkit.Target), "", "delete_target"},
		{"target change refused", http.MethodPatch, "host-groups/" + hostgroup.ID(testkit.Target), `{"enabled":false}`, "update_target"},
		{"LUN change refused", http.MethodPatch, "luns/" + testkit.Serial, `{"hostGroupIds":[]}`, "update_lun"},
	}
	for _, c := range cases {
		s := newWriteSetup(t)
		s.lio.Fail = c.fail
		if status, answer := s.send(t, c.method, c.path, c.body, nil); status != http.StatusInternalServerError {
			t.Errorf("%s: got %d %s, want 500", c.name, status, answer)
		}
	}
	s := newWriteSetup(t)
	if status, _ := s.send(t, http.MethodPost, "luns", `{"name":`, nil); status != http.StatusBadRequest {
		t.Errorf("invalid JSON: got %d, want 400", status)
	}
	os.RemoveAll(filepath.Join(s.lio.Root, "iscsi"))
	for _, c := range cases {
		if status, _ := s.send(t, c.method, c.path, c.body, nil); status != http.StatusInternalServerError {
			t.Errorf("%s without LIO state: got %d, want 500", c.name, status)
		}
	}
	for _, path := range []string{"luns", "luns/x"} {
		method := map[string]string{"luns": http.MethodPost, "luns/x": http.MethodDelete}[path]
		if status, _ := s.send(t, method, path, lunBody, nil); status != http.StatusInternalServerError {
			t.Errorf("%s %s without LIO state: got %d, want 500", method, path, status)
		}
	}
}
