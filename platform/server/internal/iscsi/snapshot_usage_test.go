package iscsi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// usageServer serves the API over a fake LIO tree whose LUN vm1 has two
// snapshots, next to another image and to a snapshot of another LUN; the
// extents of each file are given by place.
func usageServer(t *testing.T, place func(ctx context.Context, name string) ([]storage.Extent, error)) *httptest.Server {
	t.Helper()
	root := testkit.FakeLIO(t)
	image, err := lio.ReadTrimmed(filepath.Join(root, "core", "fileio_0", "vm1", "udev_path"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(image)
	for _, name := range []string{"other.img", snapshotDir + "/vm1/20261224T100000Z.img", snapshotDir + "/vm1/20261224T110000Z-auto.img", snapshotDir + "/db9/20261224T100000Z.img"} {
		testkit.Put(t, filepath.Join(dir, name), "data")
	}
	a := api{lio: lio.Reader{Root: root}, poolID: testkit.Pool, nics: oneNIC, extents: func(ctx context.Context, path string) ([]storage.Extent, error) {
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil, err
		}
		return place(ctx, rel)
	}}
	srv := httptest.NewServer(newServer("127.0.0.1:0", serviceOf(a, nil)).Handler)
	t.Cleanup(srv.Close)
	return srv
}

// TestSnapshotUsage checks the space answered for the snapshots of a LUN:
// an extent the LUN, another image or a snapshot of another LUN still holds
// in part is not freed by deleting them.
func TestSnapshotUsage(t *testing.T) {
	places := map[string][]storage.Extent{
		"vm1.img":   {{Start: 1000, Size: 100, Used: 60}, {Start: 5000, Size: 50, Used: 50}},
		"other.img": {{Start: 3000, Size: 20, Used: 20}},
		snapshotDir + "/vm1/20261224T100000Z.img":      {{Start: 1000, Size: 100, Used: 100}, {Start: 2000, Size: 50, Used: 50}},
		snapshotDir + "/vm1/20261224T110000Z-auto.img": {{Start: 2000, Size: 50, Used: 50}, {Start: 3000, Size: 20, Used: 20}, {Start: 4000, Size: 30, Used: 30}, {Start: 8000, Size: 40, Used: 10}},
		snapshotDir + "/db9/20261224T100000Z.img":      {{Start: 7000, Size: 5, Used: 5}, {Start: 8000, Size: 40, Used: 5}},
	}
	srv := usageServer(t, func(_ context.Context, name string) ([]storage.Extent, error) { return places[name], nil })
	status, answer := do(t, srv, http.MethodGet, web.APIPrefix+"ext/luns/"+testkit.Serial+"/snapshot-usage", "", testkit.User)
	want := `{"snapshotBytes":80,"snapshots":[{"id":"20261224T100000Z","heldBytes":150,"ownBytes":0},{"id":"20261224T110000Z-auto","heldBytes":110,"ownBytes":30}],"volumeBytes":`
	if status != http.StatusOK || !strings.HasPrefix(answer, want) || !strings.Contains(answer, `"freeBytes":`) {
		t.Errorf("got %d %s, want 200 starting with %s", status, answer, want)
	}
	if status, _ := do(t, srv, http.MethodGet, web.APIPrefix+"ext/luns/nope/snapshot-usage", "", testkit.User); status != http.StatusNotFound {
		t.Errorf("unknown LUN: got %d, want 404", status)
	}
}

// TestSnapshotUsageFailures checks a measure that takes too long, one that
// cannot read an image, a file deleted while it runs, and too many extents.
func TestSnapshotUsageFailures(t *testing.T) {
	path := web.APIPrefix + "ext/luns/" + testkit.Serial + "/snapshot-usage"
	slowVolume := usageServer(t, func(context.Context, string) ([]storage.Extent, error) { return nil, context.DeadlineExceeded })
	if status, answer := do(t, slowVolume, http.MethodGet, path, "", testkit.User); status != http.StatusServiceUnavailable || !strings.Contains(answer, "took more than") {
		t.Errorf("too long: got %d %s, want 503", status, answer)
	}
	broken := usageServer(t, func(context.Context, string) ([]storage.Extent, error) { return nil, syscall.EIO })
	if status, _ := do(t, broken, http.MethodGet, path, "", testkit.User); status != http.StatusInternalServerError {
		t.Errorf("unreadable image: got %d, want 500", status)
	}
	vanishing := usageServer(t, func(context.Context, string) ([]storage.Extent, error) { return nil, os.ErrNotExist })
	if status, answer := do(t, vanishing, http.MethodGet, path, "", testkit.User); status != http.StatusOK || !strings.Contains(answer, `"snapshotBytes":0`) {
		t.Errorf("files deleted meanwhile: got %d %s, want 200 with nothing held", status, answer)
	}
	huge := make([]storage.Extent, maxMeasuredExtents+1)
	extents := usageServer(t, func(context.Context, string) ([]storage.Extent, error) { return huge, nil })
	if status, answer := do(t, extents, http.MethodGet, path, "", testkit.User); status != http.StatusServiceUnavailable || !strings.Contains(answer, "too many extents") {
		t.Errorf("too many extents: got %d %s, want 503", status, answer)
	}
}
