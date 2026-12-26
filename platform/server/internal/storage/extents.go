package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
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

// Extent is one piece of the volume that a file holds: where the piece
// starts, its size, and how much of it the file uses. btrfs frees a piece
// only when no file uses any part of it.
type Extent struct{ Start, Size, Used uint64 }

// Holding is one extent held by one file. snapshot is the rank of that file
// among the measured snapshots, or -1 for any other file.
type Holding struct {
	Start, Size    uint64
	File, Snapshot int
}

// parseExtents reads the extents in one answer of btrfs, and the file offset
// of the last item read. A hole, and data kept inside the metadata, hold no
// piece of the volume.
func parseExtents(answer []byte, items int) ([]Extent, uint64, error) {
	found := []Extent{}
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
			found = append(found, Extent{start, binary.LittleEndian.Uint64(item[29:]), binary.LittleEndian.Uint64(item[45:])})
		}
	}
	return found, last, nil
}

// FileExtents returns the extents a file holds. It reads them from btrfs,
// which alone tells a whole extent from the part of it a file uses, and
// needs CAP_SYS_ADMIN for it. Data not written to the volume yet is not seen.
func FileExtents(ctx context.Context, path string) ([]Extent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var info unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &info); err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	order := binary.NativeEndian
	args := make([]byte, btrfsSearchArgsBytes+btrfsSearchBufferBytes)
	found := []Extent{}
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
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), btrfsTreeSearch, uintptr(unsafe.Pointer(&args[0]))); errno != 0 {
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

// MeasureOwn returns the bytes of the extents that only the measured
// snapshots hold: all together, which is what deleting them all would free,
// and each one alone, which is what deleting only that one would free. It
// sorts held.
func MeasureOwn(held []Holding, snapshots int) (uint64, []uint64) {
	sort.Slice(held, func(i, j int) bool {
		if held[i].Start != held[j].Start {
			return held[i].Start < held[j].Start
		}
		return held[i].File < held[j].File
	})
	var together uint64
	alone := make([]uint64, snapshots)
	for i := 0; i < len(held); {
		first := held[i]
		files, outside := 1, first.Snapshot < 0
		for i++; i < len(held) && held[i].Start == first.Start; i++ {
			if held[i].File != held[i-1].File {
				files++
			}
			outside = outside || held[i].Snapshot < 0
		}
		if outside {
			continue
		}
		together += first.Size
		if files == 1 {
			alone[first.Snapshot] += first.Size
		}
	}
	return together, alone
}

// MeasureGroups returns, for each group of files, the size of the extents
// that only files of that group hold: what deleting the group would free.
// The snapshot field of a holding is the group of its file, or -1.
func MeasureGroups(held []Holding, groups int) []uint64 {
	sort.Slice(held, func(i, j int) bool { return held[i].Start < held[j].Start })
	own := make([]uint64, groups)
	for i := 0; i < len(held); {
		first := held[i]
		alone := first.Snapshot >= 0
		for i++; i < len(held) && held[i].Start == first.Start; i++ {
			alone = alone && held[i].Snapshot == first.Snapshot
		}
		if alone {
			own[first.Snapshot] += first.Size
		}
	}
	return own
}
