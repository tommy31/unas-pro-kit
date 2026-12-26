package iscsi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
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

// fakeChanger stands in for the rtslib helper: it applies each change to the
// fake configfs tree, so that the service reads back what it asked for.
type fakeChanger struct {
	t         *testing.T
	root      string
	fail      string
	failAfter string
	ops       []string
	params    map[string]any
}

// apply records the change, fails if asked to, else updates the fake tree.
func (f *fakeChanger) Apply(_ context.Context, op string, params map[string]any) error {
	f.ops, f.params = append(f.ops, op), params
	if op == f.fail {
		return errors.New("rtslib refused")
	}
	switch op {
	case "create_lun":
		name := params["name"].(string)
		store := filepath.Join(f.root, "core", "fileio_9", name)
		testkit.Put(f.t, filepath.Join(store, "udev_path"), params["file"].(string))
		testkit.Put(f.t, filepath.Join(store, "wwn", "vpd_unit_serial"), lio.SerialPrefix+"serial-"+name)
		testkit.Put(f.t, filepath.Join(store, "attrib", "emulate_write_cache"), "1")
		for _, iqn := range params["targets"].([]string) {
			link := filepath.Join(f.root, "iscsi", iqn, lio.PortalGroup, "lun", "lun_"+name, name)
			testkit.Put(f.t, filepath.Join(filepath.Dir(link), "alua_tg_pt_gp"), "")
			if err := os.Symlink("../../../../../../target/core/fileio_9/"+name, link); err != nil {
				f.t.Fatal(err)
			}
		}
	case "delete_lun":
		os.RemoveAll(filepath.Join(f.root, "core", "fileio_9", params["name"].(string)))
	case "create_target":
		tpg := filepath.Join(f.root, "iscsi", params["iqn"].(string), lio.PortalGroup)
		testkit.Put(f.t, filepath.Join(tpg, "enable"), "1")
		testkit.Put(f.t, filepath.Join(tpg, "param", "TargetAlias"), params["alias"].(string))
		testkit.Put(f.t, filepath.Join(tpg, "attrib", "authentication"), "0")
		testkit.Put(f.t, filepath.Join(tpg, "auth", "userid"), lio.UnsetAuth)
		for _, dir := range []string{"acls", filepath.Join("np", "0.0.0.0:3260")} {
			if err := os.MkdirAll(filepath.Join(tpg, dir), 0o755); err != nil {
				f.t.Fatal(err)
			}
		}
	case "delete_target":
		os.RemoveAll(filepath.Join(f.root, "iscsi", params["iqn"].(string)))
	case "update_target":
		f.updateTarget(params)
	case "update_lun":
		f.updateLUN(params)
	case "set_chap":
		f.setCHAP(params)
	}
	if op == f.failAfter {
		return errors.New("change applied but helper failed")
	}
	return nil
}

// writeSetup is a service with writes enabled over a fake LIO tree.
type writeSetup struct {
	srv     *httptest.Server
	lio     *fakeChanger
	lunDir  string
	journal *testkit.Journal
	wr      *writer
}

// newWriteSetup starts a service that accepts changes from the owner role.
func newWriteSetup(t *testing.T) writeSetup {
	t.Helper()
	root := testkit.FakeLIO(t)
	s := writeSetup{lio: &fakeChanger{t: t, root: root}, lunDir: t.TempDir(), journal: testkit.CaptureJournal(t)}
	read := api{lio: lio.Reader{Root: root}, poolID: testkit.Pool, nics: oneNIC, extents: storage.FileExtents}
	s.wr = &writer{
		read: read, lio: lio.NewStore(read.lio, s.lio), now: testkit.FixedNow, lunDir: s.lunDir, roles: []string{"owner"},
		volume: newFakeVolume(), notify: silent{},
	}
	s.wr.space = &space.Service{Volume: s.wr.volume, Notify: silent{}, LunDir: s.lunDir}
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
		{"target removal refused", http.MethodDelete, "host-groups/" + hostGroupID(testkit.Target), "", "delete_target"},
		{"target change refused", http.MethodPatch, "host-groups/" + hostGroupID(testkit.Target), `{"enabled":false}`, "update_target"},
		{"LUN change refused", http.MethodPatch, "luns/" + testkit.Serial, `{"hostGroupIds":[]}`, "update_lun"},
	}
	for _, c := range cases {
		s := newWriteSetup(t)
		s.lio.fail = c.fail
		if status, answer := s.send(t, c.method, c.path, c.body, nil); status != http.StatusInternalServerError {
			t.Errorf("%s: got %d %s, want 500", c.name, status, answer)
		}
	}
	s := newWriteSetup(t)
	if status, _ := s.send(t, http.MethodPost, "luns", `{"name":`, nil); status != http.StatusBadRequest {
		t.Errorf("invalid JSON: got %d, want 400", status)
	}
	os.RemoveAll(filepath.Join(s.lio.root, "iscsi"))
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

const (
	secondHost = "iqn.2026-12.lan.lab:h2"
	newSerial  = "serial-db1"
)

// storeLink returns the configfs link target of a fake storage object.
func (f *fakeChanger) storeLink(name string) string {
	f.t.Helper()
	matches, err := filepath.Glob(filepath.Join(f.root, "core", "fileio_*", name))
	if err != nil || len(matches) != 1 {
		f.t.Fatalf("storage object %s: found %v (%v)", name, matches, err)
	}
	return "../../../../../../target/core/" + filepath.Base(filepath.Dir(matches[0])) + "/" + name
}

// exports maps the storage objects a fake target exports to their LUN directory.
func (f *fakeChanger) exports(iqn string) map[string]string {
	f.t.Helper()
	links, err := filepath.Glob(filepath.Join(f.root, "iscsi", iqn, lio.PortalGroup, "lun", "lun_*", "*"))
	if err != nil {
		f.t.Fatal(err)
	}
	found := map[string]string{}
	for _, link := range links {
		if dest, err := os.Readlink(link); err == nil {
			found[filepath.Base(dest)] = filepath.Dir(link)
		}
	}
	return found
}

// setExport makes a fake target export a storage object, or stop exporting it.
func (f *fakeChanger) setExport(iqn, name string, wanted bool) {
	f.t.Helper()
	dir, exported := f.exports(iqn)[name]
	switch {
	case exported && !wanted:
		os.RemoveAll(dir)
	case !exported && wanted:
		link := filepath.Join(f.root, "iscsi", iqn, lio.PortalGroup, "lun", "lun_"+name, name)
		testkit.Put(f.t, filepath.Join(filepath.Dir(link), "alua_tg_pt_gp"), "")
		if err := os.Symlink(f.storeLink(name), link); err != nil {
			f.t.Fatal(err)
		}
	}
}

// updateTarget applies an update_target change to the fake tree.
func (f *fakeChanger) updateTarget(params map[string]any) {
	f.t.Helper()
	iqn := params["iqn"].(string)
	tpg := filepath.Join(f.root, "iscsi", iqn, lio.PortalGroup)
	if alias, ok := params["alias"].(string); ok {
		testkit.Put(f.t, filepath.Join(tpg, "param", "TargetAlias"), alias)
	}
	if enabled, ok := params["enabled"].(bool); ok {
		testkit.Put(f.t, filepath.Join(tpg, "enable"), map[bool]string{true: "1", false: "0"}[enabled])
	}
	if hosts, ok := params["initiators"].([]map[string]string); ok {
		f.setHosts(filepath.Join(tpg, "acls"), hosts)
	}
	if names, ok := params["backstores"].([]string); ok {
		for name := range f.exports(iqn) {
			f.setExport(iqn, name, slices.Contains(names, name))
		}
		for _, name := range names {
			f.setExport(iqn, name, true)
		}
	}
}

// setHosts makes the fake ACL directory hold exactly the given hosts.
func (f *fakeChanger) setHosts(acls string, hosts []map[string]string) {
	f.t.Helper()
	entries, err := os.ReadDir(acls)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range entries {
		if !listsHost(hosts, e.Name()) {
			os.RemoveAll(filepath.Join(acls, e.Name()))
		}
	}
	for _, host := range hosts {
		testkit.Put(f.t, filepath.Join(acls, host["iqn"], "tag"), host["tag"])
		info := filepath.Join(acls, host["iqn"], "info")
		if _, err := os.Stat(info); err != nil {
			testkit.Put(f.t, info, lio.NoSessionPrefix+" for Initiator Endpoint: "+host["iqn"])
		}
	}
}

// updateLUN applies an update_lun change to the fake tree.
func (f *fakeChanger) updateLUN(params map[string]any) {
	f.t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.root, "iscsi"))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "iqn.") {
			f.setExport(e.Name(), params["name"].(string), slices.Contains(params["targets"].([]string), e.Name()))
		}
	}
}

// connect marks the test host as having a session open on the test target.
func (s writeSetup) connect(t *testing.T) {
	t.Helper()
	testkit.Put(t, filepath.Join(s.lio.root, "iscsi", testkit.Target, lio.PortalGroup, "acls", testkit.Host, "info"), "InitiatorName: "+testkit.Host)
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
	return &fakeVolume{checkDir: func(string) error { return nil }, clone: copyStart, overwrite: copyOver, free: storage.FreeBytes, capacity: storage.TotalBytes}
}

func (v *fakeVolume) Check(dir string) error               { return v.checkDir(dir) }
func (v *fakeVolume) Clone(src, dst string) error          { return v.clone(src, dst) }
func (v *fakeVolume) CloneOver(src, dst string) error      { return v.overwrite(src, dst) }
func (v *fakeVolume) FreeBytes(dir string) (int64, error)  { return v.free(dir) }
func (v *fakeVolume) TotalBytes(dir string) (int64, error) { return v.capacity(dir) }

// vol returns the fake volume of a writer of the tests.
func vol(wr *writer) *fakeVolume { return wr.volume.(*fakeVolume) }
