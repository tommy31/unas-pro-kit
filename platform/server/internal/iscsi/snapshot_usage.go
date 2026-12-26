package iscsi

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
	usageRoute = web.APIPrefix + "ext/luns/{id}/snapshot-usage"
	// usageTimeout bounds one measure: it asks btrfs for every extent of
	// every image, which is slow for a large image in many extents.
	usageTimeout = 30 * time.Second
	// maxMeasuredExtents bounds the memory one measure takes.
	maxMeasuredExtents = 1_000_000
)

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
func (a api) snapshotUsage(ctx context.Context, b lio.Backstore) (usageJSON, error) {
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
	held := []storage.Holding{}
	for file, path := range files {
		found, err := a.extents(ctx, path)
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted since it was listed
		}
		if err != nil {
			return usage, err
		}
		if len(held)+len(found) > maxMeasuredExtents {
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

// getSnapshotUsage answers GET /ext/luns/{id}/snapshot-usage.
func (a api) getSnapshotUsage(w http.ResponseWriter, req *http.Request) {
	stores, err := a.lio.Backstores()
	if err != nil {
		web.InternalError(w, "read backstores", err)
		return
	}
	b := lio.FindSerial(stores, req.PathValue("id"))
	if b == nil {
		web.RespondError(w, req, web.NotFound("LUN"))
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), usageTimeout)
	defer cancel()
	usage, err := a.snapshotUsage(ctx, *b)
	if errors.Is(err, context.DeadlineExceeded) {
		err = web.Refuse(http.StatusServiceUnavailable, "ErrUnavailable", fmt.Sprintf("measuring the snapshots of %q took more than %s", b.Name, usageTimeout))
	}
	if err != nil {
		web.RespondError(w, req, err)
		return
	}
	web.WriteJSON(w, http.StatusOK, usage)
}
