package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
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
	want := []Extent{{1 << 30, 1 << 20, 1 << 19}, {2 << 30, 8 << 20, 8 << 20}}
	if err != nil || last != 4<<20 || !cmp.Equal(found, want) {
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
		held     []Holding
		together uint64
		alone    []uint64
	}{
		{"nothing", nil, 0, []uint64{0, 0}},
		{"all shared with the LUN", []Holding{{10, 100, 0, -1}, {10, 100, 1, 0}, {10, 100, 2, 1}}, 0, []uint64{0, 0}},
		{"shared between snapshots only", []Holding{{10, 100, 1, 0}, {10, 100, 2, 1}, {50, 7, 0, -1}}, 100, []uint64{0, 0}},
		{"one snapshot alone", []Holding{{10, 100, 1, 0}, {20, 30, 2, 1}, {20, 30, 1, 0}, {30, 5, 2, 1}}, 135, []uint64{100, 5}},
		{"twice in the same file", []Holding{{10, 100, 1, 0}, {10, 100, 1, 0}}, 100, []uint64{100, 0}},
		{"the LUN keeps a part", []Holding{{10, 100, 2, 1}, {10, 100, 0, -1}, {10, 100, 0, -1}}, 0, []uint64{0, 0}},
	}
	for _, c := range cases {
		together, alone := MeasureOwn(c.held, 2)
		if together != c.together || !cmp.Equal(alone, c.alone) {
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
	found, err := FileExtents(context.Background(), full)
	var errno syscall.Errno
	switch {
	case err == nil:
		var used uint64
		for _, e := range found {
			used += e.Used
		}
		if used < 1<<20 {
			t.Errorf("1 MiB of data on btrfs: got %d bytes in %v", used, found)
		}
	case !errors.As(err, &errno) || !strings.Contains(err.Error(), "list the extents of"):
		t.Errorf("not on btrfs: got %v, want the refusal of the system", err)
	}
	if _, err := FileExtents(context.Background(), filepath.Join(dir, "missing.img")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: got %v, want not exist", err)
	}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := FileExtents(stopped, full); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: got %v, want cancelled", err)
	}
}
