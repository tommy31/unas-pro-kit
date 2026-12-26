package snapshot

import (
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	lunBody         = `{"name":"db1","storagePoolId":"` + testkit.Pool + `","quota":1,"provisionType":"thin","dataSync":"disabled","recordSize":"64K","compressionLevel":"default","hostGroupIds":[]}`
	testVolumeBytes = int64(100) << 30
)

// fakeVolume stands for the volume of the LUN images: it copies files whole
// and reads the real space, unless a test replaces one of its calls.
type fakeVolume struct {
	clone, overwrite func(src, dst string) error
	free, capacity   func(dir string) (int64, error)
}

func (v *fakeVolume) Check(string) error                   { return nil }
func (v *fakeVolume) Clone(src, dst string) error          { return v.clone(src, dst) }
func (v *fakeVolume) CloneOver(src, dst string) error      { return v.overwrite(src, dst) }
func (v *fakeVolume) FreeBytes(dir string) (int64, error)  { return v.free(dir) }
func (v *fakeVolume) TotalBytes(dir string) (int64, error) { return v.capacity(dir) }

// silent drops the events a service raises.
type silent struct{}

func (silent) Raise(string, string) {}

// setup is the snapshots of the LUNs of a fake LIO tree, behind their routes
// and those of the LUNs, with changes allowed to the owner.
type setup struct {
	lio       *testkit.Changer
	journal   *testkit.Journal
	lunDir    string
	volume    *fakeVolume
	space     *space.Service
	snapshots *Service
	h         http.Handler
}

// newSetup serves the fake LIO tree of the tests, with an empty image directory.
func newSetup(t *testing.T) setup {
	t.Helper()
	root := testkit.FakeLIO(t)
	s := setup{lio: &testkit.Changer{T: t, Root: root}, journal: testkit.CaptureJournal(t), lunDir: t.TempDir()}
	s.volume = &fakeVolume{clone: testkit.CopyStart, overwrite: testkit.CopyOver, free: storage.FreeBytes, capacity: storage.TotalBytes}
	store := lio.NewStore(lio.Reader{Root: root}, s.lio)
	s.space = &space.Service{Volume: s.volume, Notify: silent{}, LunDir: s.lunDir}
	luns := &lun.Service{LIO: store, PoolID: testkit.Pool, Dir: s.lunDir, Volume: s.volume}
	s.snapshots = &Service{LIO: store, Dir: s.lunDir, Volume: s.volume, Space: s.space, LUNs: luns, Notify: silent{}, Now: testkit.FixedNow, Extents: storage.FileExtents}
	luns.Snapshots = s.snapshots
	gate := web.Changes{Roles: []string{"owner"}, Lock: store}
	mux := http.NewServeMux()
	lun.Handler{LUNs: luns, Changes: gate}.ReadRoutes(mux)
	lun.Handler{LUNs: luns, Changes: gate}.WriteRoutes(mux)
	h := Handler{Snapshots: s.snapshots, Changes: gate}
	h.ReadRoutes(mux)
	h.WriteRoutes(mux)
	s.h = testkit.OverHTTP(t, mux)
	return s
}

// send sends a call as the owner with a valid CSRF token, unless headers say otherwise.
func (s setup) send(t *testing.T, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	return testkit.Call(t, s.h, method, web.DrivePrefix+path, body, headers)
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

// reserve gives the service the default reserve, on a volume that has the
// given share of its space free.
func (s setup) reserve(freePercent int64) {
	s.space.Reserve = space.Reserve{WarnPercent: 15, BlockPercent: 10}
	s.volume.capacity = func(string) (int64, error) { return testVolumeBytes, nil }
	s.volume.free = func(string) (int64, error) { return testVolumeBytes / 100 * freePercent, nil }
}

// readOnly serves the snapshots of a LIO tree by a service that changes
// nothing, with the extents of each file given by extents.
func readOnly(t *testing.T, root string, extents func(ctx context.Context, path string) ([]storage.Extent, error)) http.Handler {
	t.Helper()
	testkit.CaptureJournal(t)
	mux := http.NewServeMux()
	Handler{Snapshots: &Service{LIO: lio.NewStore(lio.Reader{Root: root}, nil), Extents: extents}}.ReadRoutes(mux)
	return testkit.OverHTTP(t, mux)
}
