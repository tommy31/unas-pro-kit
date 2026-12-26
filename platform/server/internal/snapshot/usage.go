package snapshot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	// UsageTimeout bounds one measure: it asks btrfs for every extent of
	// every image, which is slow for a large image in many extents.
	UsageTimeout = 30 * time.Second
	// MaxMeasuredExtents bounds the memory one measure takes.
	MaxMeasuredExtents = 1_000_000
)

// SnapshotUsage is the space of one snapshot: the data it holds, and
// what deleting it alone would free.
type SnapshotUsage struct {
	ID        string `json:"id"`
	HeldBytes uint64 `json:"heldBytes"`
	OwnBytes  uint64 `json:"ownBytes"`
}

// Usage is the space the snapshots of one LUN take on their volume.
// SnapshotBytes is what deleting them all would free.
type Usage struct {
	SnapshotBytes uint64          `json:"snapshotBytes"`
	Snapshots     []SnapshotUsage `json:"snapshots"`
	VolumeBytes   uint64          `json:"volumeBytes"`
	FreeBytes     uint64          `json:"freeBytes"`
}

// ImageFiles lists the files that may share data with a snapshot kept under
// dir: the files of dir, and those of each snapshot directory.
func ImageFiles(dir string) ([]string, error) {
	dirs := []string{dir}
	kept, err := os.ReadDir(filepath.Join(dir, Dir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("list the snapshot directories: %w", err)
	}
	for _, e := range kept {
		if e.IsDir() {
			dirs = append(dirs, filepath.Join(dir, Dir, e.Name()))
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

// Measure tells the space the snapshots of the LUN with this identifier
// take, within UsageTimeout.
func (s *Service) Measure(ctx context.Context, id string) (Usage, error) {
	stores, err := s.LIO.Backstores()
	if err != nil {
		return Usage{}, fmt.Errorf("read backstores: %w", err)
	}
	b := lio.FindSerial(stores, id)
	if b == nil {
		return Usage{}, web.NotFound("LUN")
	}
	ctx, cancel := context.WithTimeout(ctx, UsageTimeout)
	defer cancel()
	usage, err := s.measure(ctx, *b)
	if errors.Is(err, context.DeadlineExceeded) {
		err = web.Refuse(http.StatusServiceUnavailable, "ErrUnavailable", fmt.Sprintf("measuring the snapshots of %q took more than %s", b.Name, UsageTimeout))
	}
	return usage, err
}

// measure tells the space the snapshots of one LUN take. Only the files
// under the directory of its image are looked at: nothing else on the
// volume is expected to share data with a LUN.
func (s *Service) measure(ctx context.Context, b lio.Backstore) (Usage, error) {
	list, err := ListOf(b)
	if err != nil {
		return Usage{}, err
	}
	usage := Usage{Snapshots: make([]SnapshotUsage, len(list))}
	rank := map[string]int{}
	for i, snap := range list {
		usage.Snapshots[i].ID = snap.ID
		rank[filepath.Join(DirOf(b), snap.ID+".img")] = i
	}
	dir := filepath.Dir(b.File)
	files, err := ImageFiles(dir)
	if err != nil {
		return usage, err
	}
	held := []storage.Holding{}
	for file, path := range files {
		found, err := s.Extents(ctx, path)
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted since it was listed
		}
		if err != nil {
			return usage, err
		}
		if len(held)+len(found) > MaxMeasuredExtents {
			return usage, web.Refuse(http.StatusServiceUnavailable, "ErrUnavailable", "the images are in too many extents to be measured")
		}
		snapshot, measured := rank[path]
		if !measured {
			snapshot = -1
		}
		for _, e := range found {
			held = append(held, storage.Holding{Start: e.Start, Size: e.Size, File: file, Snapshot: snapshot})
			if measured {
				usage.Snapshots[snapshot].HeldBytes += e.Used
			}
		}
	}
	together, alone := storage.MeasureOwn(held, len(list))
	usage.SnapshotBytes = together
	for i, bytes := range alone {
		usage.Snapshots[i].OwnBytes = bytes
	}
	usage.VolumeBytes, usage.FreeBytes, err = storage.VolumeSpace(dir)
	return usage, err
}
