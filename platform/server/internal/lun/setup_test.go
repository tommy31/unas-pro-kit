package lun

import (
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// groupTarget is the target of the second host group that addTarget gives the tree.
const groupTarget = "iqn.2026-12.lan.unas:lab"

const lunBody = `{"name":"db1","storagePoolId":"` + testkit.Pool + `","quota":1,"provisionType":"thin","dataSync":"disabled","recordSize":"64K","compressionLevel":"default","hostGroupIds":[]}`

// fakeVolume accepts every directory, unless a test says otherwise, and reads the real space.
type fakeVolume struct{ check func(dir string) error }

func (v *fakeVolume) Check(dir string) error {
	if v.check != nil {
		return v.check(dir)
	}
	return nil
}

func (v *fakeVolume) FreeBytes(dir string) (int64, error) { return storage.FreeBytes(dir) }

// fakeSnapshots records what a deleted LUN asks of its snapshots, and fails when told to.
type fakeSnapshots struct {
	held, removeErr, dropErr error
	removed, dropped         []string
}

func (f *fakeSnapshots) CheckNotHeld(lio.Backstore) error { return f.held }

func (f *fakeSnapshots) Remove(b lio.Backstore) error {
	f.removed = append(f.removed, b.Name)
	return f.removeErr
}

func (f *fakeSnapshots) DropSchedule(id string) error {
	f.dropped = append(f.dropped, id)
	return f.dropErr
}

// setup is the LUNs of a fake LIO tree, behind their routes, with changes
// allowed to the owner.
type setup struct {
	lio       *testkit.Changer
	journal   *testkit.Journal
	lunDir    string
	luns      *Service
	volume    *fakeVolume
	snapshots *fakeSnapshots
	h         http.Handler
}

// newSetup serves the LUNs of the fake LIO tree of the tests, with an empty image directory.
func newSetup(t *testing.T) setup {
	t.Helper()
	root := testkit.FakeLIO(t)
	s := setup{lio: &testkit.Changer{T: t, Root: root}, journal: testkit.CaptureJournal(t), lunDir: t.TempDir(), volume: &fakeVolume{}, snapshots: &fakeSnapshots{}}
	store := lio.NewStore(lio.Reader{Root: root}, s.lio)
	s.luns = &Service{LIO: store, PoolID: testkit.Pool, Dir: s.lunDir, Volume: s.volume, Snapshots: s.snapshots}
	mux := http.NewServeMux()
	h := Handler{LUNs: s.luns, Changes: web.Changes{Roles: []string{"owner"}, Lock: store}}
	h.ReadRoutes(mux)
	h.WriteRoutes(mux)
	s.h = mux
	return s
}

// send sends a call as the owner with a valid CSRF token, unless headers say otherwise.
func (s setup) send(t *testing.T, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	return testkit.Call(t, s.h, method, web.DrivePrefix+path, body, headers)
}

// addTarget gives the fake tree one more host group, that exports nothing,
// and forgets that change: the tests count the ones the LUNs ask for.
func (s setup) addTarget(t *testing.T, iqn string) {
	t.Helper()
	if err := s.lio.Apply(context.Background(), "create_target", map[string]any{"iqn": iqn, "alias": "Lab"}); err != nil {
		t.Fatal(err)
	}
	s.lio.Ops, s.lio.Params = nil, nil
}

// images lists the files left in the LUN directory.
func (s setup) images(t *testing.T) []string {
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

// readOnly serves the LUNs of a LIO tree by a service that changes nothing.
func readOnly(t *testing.T, root string) http.Handler {
	t.Helper()
	testkit.CaptureJournal(t)
	mux := http.NewServeMux()
	Handler{LUNs: &Service{LIO: lio.NewStore(lio.Reader{Root: root}, nil), PoolID: testkit.Pool}}.ReadRoutes(mux)
	return mux
}
