package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"unas-kitd/internal/lio"
	"unas-kitd/internal/testkit"
	"unas-kitd/internal/web"
)

// searchItem builds one item of an answer of btrfs: its header, then the
// item itself.
func searchItem(offset uint64, item []byte) []byte {
	header := make([]byte, btrfsSearchHeaderBytes)
	binary.NativeEndian.PutUint64(header[16:], offset)
	binary.NativeEndian.PutUint32(header[24:], btrfsExtentDataKey)
	binary.NativeEndian.PutUint32(header[28:], uint32(len(item)))
	return append(header, item...)
}

// fileExtentItem builds a btrfs file extent of the given kind (1 written,
// 2 reserved) that uses used bytes of the extent of size bytes at start.
func fileExtentItem(kind byte, start, size, used uint64) []byte {
	item := make([]byte, btrfsFileExtentBytes)
	item[20] = kind
	binary.LittleEndian.PutUint64(item[21:], start)
	binary.LittleEndian.PutUint64(item[29:], size)
	binary.LittleEndian.PutUint64(item[45:], used)
	return item
}

// TestParseExtents checks what is kept of an answer of btrfs: written and
// reserved extents, neither holes nor data kept inside the metadata.
func TestParseExtents(t *testing.T) {
	inline := make([]byte, 30) // kind 0, then its data
	answer := bytes.Join([][]byte{
		searchItem(0, fileExtentItem(1, 1<<30, 1<<20, 1<<19)),
		searchItem(1<<19, fileExtentItem(1, 0, 0, 1<<20)),
		searchItem(3<<19, inline),
		searchItem(4<<20, fileExtentItem(2, 2<<30, 8<<20, 8<<20)),
	}, nil)
	found, last, err := parseExtents(answer, 4)
	want := []extent{{1 << 30, 1 << 20, 1 << 19}, {2 << 30, 8 << 20, 8 << 20}}
	if err != nil || last != 4<<20 || !reflect.DeepEqual(found, want) {
		t.Errorf("got %v, last %d (%v), want %v, last %d", found, last, err, want, 4<<20)
	}
	if _, _, err := parseExtents(answer[:len(answer)-1], 4); err == nil {
		t.Error("an answer cut in an item: no error")
	}
	if _, _, err := parseExtents(answer[:btrfsSearchHeaderBytes-1], 1); err == nil {
		t.Error("an answer cut in a header: no error")
	}
}

// TestMeasureOwn checks what the snapshots hold alone and together. An
// extent counts whole, and only when no other file holds a part of it.
func TestMeasureOwn(t *testing.T) {
	cases := []struct {
		name     string
		held     []holding
		together uint64
		alone    []uint64
	}{
		{"nothing", nil, 0, []uint64{0, 0}},
		{"all shared with the LUN", []holding{{10, 100, 0, -1}, {10, 100, 1, 0}, {10, 100, 2, 1}}, 0, []uint64{0, 0}},
		{"shared between snapshots only", []holding{{10, 100, 1, 0}, {10, 100, 2, 1}, {50, 7, 0, -1}}, 100, []uint64{0, 0}},
		{"one snapshot alone", []holding{{10, 100, 1, 0}, {20, 30, 2, 1}, {20, 30, 1, 0}, {30, 5, 2, 1}}, 135, []uint64{100, 5}},
		{"twice in the same file", []holding{{10, 100, 1, 0}, {10, 100, 1, 0}}, 100, []uint64{100, 0}},
		{"the LUN keeps a part", []holding{{10, 100, 2, 1}, {10, 100, 0, -1}, {10, 100, 0, -1}}, 0, []uint64{0, 0}},
	}
	for _, c := range cases {
		together, alone := measureOwn(c.held, 2)
		if together != c.together || !reflect.DeepEqual(alone, c.alone) {
			t.Errorf("%s: got %d together and %v alone, want %d and %v", c.name, together, alone, c.together, c.alone)
		}
	}
}

// TestFileExtents checks the files the extents cannot be read from. Reading
// them needs btrfs and is checked on the NAS.
func TestFileExtents(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "full.img")
	if err := os.WriteFile(full, bytes.Repeat([]byte("x"), 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	testkit.WriteStart(t, full, "synced")
	found, err := fileExtents(context.Background(), full)
	var errno syscall.Errno
	switch {
	case err == nil:
		var used uint64
		for _, e := range found {
			used += e.used
		}
		if used < 1<<20 {
			t.Errorf("1 MiB of data on btrfs: got %d bytes in %v", used, found)
		}
	case !errors.As(err, &errno) || !strings.Contains(err.Error(), "list the extents of"):
		t.Errorf("not on btrfs: got %v, want the refusal of the system", err)
	}
	if _, err := fileExtents(context.Background(), filepath.Join(dir, "missing.img")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: got %v, want not exist", err)
	}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fileExtents(stopped, full); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: got %v, want cancelled", err)
	}
}

// usageServer serves the API over a fake LIO tree whose LUN vm1 has two
// snapshots, next to another image and to a snapshot of another LUN; the
// extents of each file are given by place.
func usageServer(t *testing.T, place func(ctx context.Context, name string) ([]extent, error)) *httptest.Server {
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
	a := api{readRoles: []string{"owner"}, lio: lio.Reader{Root: root}, poolID: testkit.Pool, nics: oneNIC, extents: func(ctx context.Context, path string) ([]extent, error) {
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil, err
		}
		return place(ctx, rel)
	}}
	srv := httptest.NewServer(newServer("127.0.0.1:0", a, nil).Handler)
	t.Cleanup(srv.Close)
	return srv
}

// TestSnapshotUsage checks the space answered for the snapshots of a LUN:
// an extent the LUN, another image or a snapshot of another LUN still holds
// in part is not freed by deleting them.
func TestSnapshotUsage(t *testing.T) {
	places := map[string][]extent{
		"vm1.img":   {{1000, 100, 60}, {5000, 50, 50}},
		"other.img": {{3000, 20, 20}},
		snapshotDir + "/vm1/20261224T100000Z.img":      {{1000, 100, 100}, {2000, 50, 50}},
		snapshotDir + "/vm1/20261224T110000Z-auto.img": {{2000, 50, 50}, {3000, 20, 20}, {4000, 30, 30}, {8000, 40, 10}},
		snapshotDir + "/db9/20261224T100000Z.img":      {{7000, 5, 5}, {8000, 40, 5}},
	}
	srv := usageServer(t, func(_ context.Context, name string) ([]extent, error) { return places[name], nil })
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
	slowVolume := usageServer(t, func(context.Context, string) ([]extent, error) { return nil, context.DeadlineExceeded })
	if status, answer := do(t, slowVolume, http.MethodGet, path, "", testkit.User); status != http.StatusServiceUnavailable || !strings.Contains(answer, "took more than") {
		t.Errorf("too long: got %d %s, want 503", status, answer)
	}
	broken := usageServer(t, func(context.Context, string) ([]extent, error) { return nil, syscall.EIO })
	if status, _ := do(t, broken, http.MethodGet, path, "", testkit.User); status != http.StatusInternalServerError {
		t.Errorf("unreadable image: got %d, want 500", status)
	}
	vanishing := usageServer(t, func(context.Context, string) ([]extent, error) { return nil, os.ErrNotExist })
	if status, answer := do(t, vanishing, http.MethodGet, path, "", testkit.User); status != http.StatusOK || !strings.Contains(answer, `"snapshotBytes":0`) {
		t.Errorf("files deleted meanwhile: got %d %s, want 200 with nothing held", status, answer)
	}
	huge := make([]extent, maxMeasuredExtents+1)
	extents := usageServer(t, func(context.Context, string) ([]extent, error) { return huge, nil })
	if status, answer := do(t, extents, http.MethodGet, path, "", testkit.User); status != http.StatusServiceUnavailable || !strings.Contains(answer, "too many extents") {
		t.Errorf("too many extents: got %d %s, want 503", status, answer)
	}
}
