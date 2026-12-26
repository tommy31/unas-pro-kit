package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
	"unsafe"
)

const (
	usageRoute = apiPrefix + "ext/luns/{id}/snapshot-usage"
	// usageTimeout bounds one measure: it asks btrfs for every extent of
	// every image, which is slow for a large image in many extents.
	usageTimeout = 30 * time.Second
	// maxMeasuredExtents bounds the memory one measure takes.
	maxMeasuredExtents = 1_000_000

	// The btrfs call that lists the extents of a file (BTRFS_IOC_TREE_SEARCH_V2)
	// and the layout of its request and of its answer.
	btrfsTreeSearch        = 0xC0709411
	btrfsSearchKeyBytes    = 104
	btrfsSearchArgsBytes   = btrfsSearchKeyBytes + 8
	btrfsSearchBufferBytes = 64 << 10
	btrfsSearchHeaderBytes = 32
	btrfsExtentDataKey     = 108
	btrfsFileExtentBytes   = 53
	btrfsInlineExtent      = 0
)

// extent is one piece of the volume that a file holds: where the piece
// starts, its size, and how much of it the file uses. btrfs frees a piece
// only when no file uses any part of it.
type extent struct{ start, size, used uint64 }

// holding is one extent held by one file. snapshot is the rank of that file
// among the measured snapshots, or -1 for any other file.
type holding struct {
	start, size    uint64
	file, snapshot int
}

// snapshotUsageJSON is the space of one snapshot: the data it holds, and
// what deleting it alone would free.
type snapshotUsageJSON struct {
	ID        string `json:"id"`
	HeldBytes uint64 `json:"heldBytes"`
	OwnBytes  uint64 `json:"ownBytes"`
}

// usageJSON is the space the snapshots of one LUN take on their volume.
// SnapshotBytes is what deleting them all would free.
type usageJSON struct {
	SnapshotBytes uint64              `json:"snapshotBytes"`
	Snapshots     []snapshotUsageJSON `json:"snapshots"`
	VolumeBytes   uint64              `json:"volumeBytes"`
	FreeBytes     uint64              `json:"freeBytes"`
}

// parseExtents reads the extents in one answer of btrfs, and the file offset
// of the last item read. A hole, and data kept inside the metadata, hold no
// piece of the volume.
func parseExtents(answer []byte, items int) ([]extent, uint64, error) {
	found := []extent{}
	var last uint64
	for range items {
		if len(answer) < btrfsSearchHeaderBytes {
			return nil, 0, errors.New("the answer of btrfs is cut in an item header")
		}
		last = binary.NativeEndian.Uint64(answer[16:])
		size := int(binary.NativeEndian.Uint32(answer[28:]))
		answer = answer[btrfsSearchHeaderBytes:]
		if len(answer) < size {
			return nil, 0, errors.New("the answer of btrfs is cut in an item")
		}
		item := answer[:size]
		answer = answer[size:]
		if size < btrfsFileExtentBytes || item[20] == btrfsInlineExtent {
			continue
		}
		if start := binary.LittleEndian.Uint64(item[21:]); start != 0 {
			found = append(found, extent{start, binary.LittleEndian.Uint64(item[29:]), binary.LittleEndian.Uint64(item[45:])})
		}
	}
	return found, last, nil
}

// fileExtents returns the extents a file holds. It reads them from btrfs,
// which alone tells a whole extent from the part of it a file uses, and
// needs CAP_SYS_ADMIN for it. Data not written to the volume yet is not seen.
func fileExtents(ctx context.Context, path string) ([]extent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var info syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &info); err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	order := binary.NativeEndian
	args := make([]byte, btrfsSearchArgsBytes+btrfsSearchBufferBytes)
	found := []extent{}
	var next uint64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		clear(args[:btrfsSearchArgsBytes])
		order.PutUint64(args[8:], info.Ino)                 // min_objectid
		order.PutUint64(args[16:], info.Ino)                // max_objectid
		order.PutUint64(args[24:], next)                    // min_offset
		order.PutUint64(args[32:], math.MaxUint64)          // max_offset
		order.PutUint64(args[48:], math.MaxUint64)          // max_transid
		order.PutUint32(args[56:], btrfsExtentDataKey)      // min_type
		order.PutUint32(args[60:], btrfsExtentDataKey)      // max_type
		order.PutUint32(args[64:], math.MaxUint32)          // nr_items
		order.PutUint64(args[104:], btrfsSearchBufferBytes) // buf_size
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), btrfsTreeSearch, uintptr(unsafe.Pointer(&args[0]))); errno != 0 {
			return nil, fmt.Errorf("list the extents of %s: %w", path, errno)
		}
		items := int(order.Uint32(args[64:]))
		if items == 0 {
			return found, nil
		}
		page, last, err := parseExtents(args[btrfsSearchArgsBytes:], items)
		if err != nil {
			return nil, fmt.Errorf("list the extents of %s: %w", path, err)
		}
		found = append(found, page...)
		if last == math.MaxUint64 {
			return found, nil
		}
		next = last + 1
	}
}

// measureOwn returns the bytes of the extents that only the measured
// snapshots hold: all together, which is what deleting them all would free,
// and each one alone, which is what deleting only that one would free. It
// sorts held.
func measureOwn(held []holding, snapshots int) (uint64, []uint64) {
	sort.Slice(held, func(i, j int) bool {
		if held[i].start != held[j].start {
			return held[i].start < held[j].start
		}
		return held[i].file < held[j].file
	})
	var together uint64
	alone := make([]uint64, snapshots)
	for i := 0; i < len(held); {
		first := held[i]
		files, outside := 1, first.snapshot < 0
		for i++; i < len(held) && held[i].start == first.start; i++ {
			if held[i].file != held[i-1].file {
				files++
			}
			outside = outside || held[i].snapshot < 0
		}
		if outside {
			continue
		}
		together += first.size
		if files == 1 {
			alone[first.snapshot] += first.size
		}
	}
	return together, alone
}

// imageFiles lists the files that may share data with a snapshot kept under
// dir: the files of dir, and those of each snapshot directory.
func imageFiles(dir string) ([]string, error) {
	dirs := []string{dir}
	kept, err := os.ReadDir(filepath.Join(dir, snapshotDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("list the snapshot directories: %w", err)
	}
	for _, e := range kept {
		if e.IsDir() {
			dirs = append(dirs, filepath.Join(dir, snapshotDir, e.Name()))
		}
	}
	files := []string{}
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", d, err)
		}
		for _, e := range entries {
			if e.Type().IsRegular() {
				files = append(files, filepath.Join(d, e.Name()))
			}
		}
	}
	return files, nil
}

// snapshotUsage measures the space the snapshots of one LUN take. Only the
// files under the directory of its image are looked at: nothing else on the
// volume is expected to share data with a LUN.
func (a api) snapshotUsage(ctx context.Context, b backstore) (usageJSON, error) {
	list, err := listSnapshots(b)
	if err != nil {
		return usageJSON{}, err
	}
	usage := usageJSON{Snapshots: make([]snapshotUsageJSON, len(list))}
	rank := map[string]int{}
	for i, snap := range list {
		usage.Snapshots[i].ID = snap.ID
		rank[filepath.Join(snapshotsOf(b), snap.ID+".img")] = i
	}
	dir := filepath.Dir(b.File)
	files, err := imageFiles(dir)
	if err != nil {
		return usage, err
	}
	held := []holding{}
	for file, path := range files {
		found, err := a.extents(ctx, path)
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted since it was listed
		}
		if err != nil {
			return usage, err
		}
		if len(held)+len(found) > maxMeasuredExtents {
			return usage, &refusal{http.StatusServiceUnavailable, "ErrUnavailable", "the images are in too many extents to be measured"}
		}
		snapshot, measured := rank[path]
		if !measured {
			snapshot = -1
		}
		for _, e := range found {
			held = append(held, holding{e.start, e.size, file, snapshot})
			if measured {
				usage.Snapshots[snapshot].HeldBytes += e.used
			}
		}
	}
	together, alone := measureOwn(held, len(list))
	usage.SnapshotBytes = together
	for i, bytes := range alone {
		usage.Snapshots[i].OwnBytes = bytes
	}
	var volume syscall.Statfs_t
	if err := syscall.Statfs(dir, &volume); err != nil {
		return usage, fmt.Errorf("space of %s: %w", dir, err)
	}
	usage.VolumeBytes, usage.FreeBytes = volume.Blocks*uint64(volume.Bsize), volume.Bavail*uint64(volume.Bsize)
	return usage, nil
}

// getSnapshotUsage answers GET /ext/luns/{id}/snapshot-usage.
func (a api) getSnapshotUsage(w http.ResponseWriter, req *http.Request) {
	stores, err := a.lio.backstores()
	if err != nil {
		internalError(w, "read backstores", err)
		return
	}
	for _, b := range stores {
		if b.Serial != req.PathValue("id") {
			continue
		}
		ctx, cancel := context.WithTimeout(req.Context(), usageTimeout)
		defer cancel()
		usage, err := a.snapshotUsage(ctx, b)
		if errors.Is(err, context.DeadlineExceeded) {
			err = &refusal{http.StatusServiceUnavailable, "ErrUnavailable", fmt.Sprintf("measuring the snapshots of %q took more than %s", b.Name, usageTimeout)}
		}
		if err != nil {
			respondError(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, usage)
		return
	}
	writeError(w, http.StatusNotFound, "ErrNotFound", "no LUN with this identifier")
}
