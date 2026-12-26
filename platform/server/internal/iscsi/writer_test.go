package iscsi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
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
	wr      *writer
}

// newWriteSetup starts a service that accepts changes from the owner role.
func newWriteSetup(t *testing.T) writeSetup {
	t.Helper()
	root := testkit.FakeLIO(t)
	s := writeSetup{lio: &testkit.Changer{T: t, Root: root}, lunDir: t.TempDir(), journal: testkit.CaptureJournal(t)}
	read := api{lio: lio.Reader{Root: root}, poolID: testkit.Pool, nics: oneNIC, extents: storage.FileExtents}
	s.wr = &writer{
		read: read, lio: lio.NewStore(read.lio, s.lio), now: testkit.FixedNow, lunDir: s.lunDir, roles: []string{"owner"},
		volume: newFakeVolume(), notify: silent{},
	}
	s.wr.space = &space.Service{Volume: s.wr.volume, Notify: silent{}, LunDir: s.lunDir}
	s.wr.luns = &lun.Service{LIO: s.wr.lio, PoolID: testkit.Pool, Dir: s.lunDir, Volume: s.wr.volume}
	wr := s.wr
	s.wr.snapshots = &snapshot.Service{
		LIO: wr.lio, Dir: s.lunDir, Volume: wr.volume, Space: wr.space, LUNs: wr.luns, Notify: silent{},
		Now: func() time.Time { return wr.now() }, Extents: read.extents,
	}
	s.wr.luns.Snapshots = s.wr.snapshots
	s.srv = httptest.NewServer(newServer("127.0.0.1:0", serviceOf(read, s.wr)).Handler)
	t.Cleanup(s.srv.Close)
	return s
}

// send sends a change as the owner with a valid CSRF token, unless headers say otherwise.
func (s writeSetup) send(t *testing.T, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.srv.URL+web.APIPrefix+path, strings.NewReader(body))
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

// images lists the files left in the LUN directory.
func (s writeSetup) images(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(s.lunDir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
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

// fakeVolume stands for the volume of the LUN images: it copies files
// whole and reads the real space, unless a test replaces one of its calls.
type fakeVolume struct {
	checkDir         func(dir string) error
	clone, overwrite func(src, dst string) error
	free, capacity   func(dir string) (int64, error)
}

// newFakeVolume returns a volume that accepts every directory.
func newFakeVolume() *fakeVolume {
	return &fakeVolume{checkDir: func(string) error { return nil }, clone: testkit.CopyStart, overwrite: testkit.CopyOver, free: storage.FreeBytes, capacity: storage.TotalBytes}
}

func (v *fakeVolume) Check(dir string) error               { return v.checkDir(dir) }
func (v *fakeVolume) Clone(src, dst string) error          { return v.clone(src, dst) }
func (v *fakeVolume) CloneOver(src, dst string) error      { return v.overwrite(src, dst) }
func (v *fakeVolume) FreeBytes(dir string) (int64, error)  { return v.free(dir) }
func (v *fakeVolume) TotalBytes(dir string) (int64, error) { return v.capacity(dir) }

// vol returns the fake volume of a writer of the tests.
func vol(wr *writer) *fakeVolume { return wr.volume.(*fakeVolume) }
