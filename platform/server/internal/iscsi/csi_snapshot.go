package iscsi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// volumeSource names the snapshot a new volume starts from: the one
// Kubernetes named, or any other snapshot of the volume by its identifier.
type volumeSource struct {
	Volume   string `json:"volume"`
	Snapshot string `json:"snapshot"`
}

// volumeSnapshotJSON is one snapshot that Kubernetes took of a volume.
type volumeSnapshotJSON struct {
	Name      string    `json:"name"`
	Volume    string    `json:"volume"`
	CreatedAt time.Time `json:"createdAt"`
	SizeBytes int64     `json:"sizeBytes"`
}

// badSnapshotName refuses a name outside the ones of the Kubernetes snapshotter.
func badSnapshotName() *web.Refusal {
	return web.BadRequest("snapshot name: 'snapshot-' followed by 1 to 59 lower-case letters, digits or '-'")
}

// store returns the storage object of a volume, whose image must be in the
// LUN directory: a snapshot is a copy that shares its data.
func (c csiAPI) store(name string) (lio.Backstore, error) {
	if !volumeNamePattern.MatchString(name) {
		return lio.Backstore{}, badVolumeName()
	}
	stores, err := c.wr.lio.Backstores()
	if err != nil {
		return lio.Backstore{}, err
	}
	b := lio.FindStore(stores, name)
	if b == nil {
		return lio.Backstore{}, web.NotFound("volume")
	}
	if filepath.Dir(b.File) != filepath.Clean(c.wr.lunDir) {
		return lio.Backstore{}, web.Conflict("the image of %q is outside %s: it cannot be snapshotted", name, c.wr.lunDir)
	}
	return *b, nil
}

// heldSnapshot is a snapshot Kubernetes took, with the volume it is of.
type heldSnapshot struct {
	snapshot.Snapshot
	Volume string
}

// held returns the snapshot Kubernetes named so, of any volume, or nil when
// there is none. Kubernetes gives each snapshot a name of its own.
func (c csiAPI) held(name string) (*heldSnapshot, error) {
	files, err := filepath.Glob(filepath.Join(c.wr.lunDir, snapshot.Dir, "*", "*"+snapshot.KubernetesMark+name+".img"))
	if err != nil {
		return nil, fmt.Errorf("look for snapshot %s: %w", name, err)
	}
	for _, file := range files {
		snap, ours := snapshot.ReadID(strings.TrimSuffix(filepath.Base(file), ".img"))
		if !ours || snap.Kubernetes != name {
			continue
		}
		info, err := os.Stat(file)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", name, err)
		}
		snap.SizeBytes = info.Size()
		return &heldSnapshot{Snapshot: snap, Volume: filepath.Base(filepath.Dir(file))}, nil
	}
	return nil, nil
}

// putSnapshot answers PUT /volumes/{name}/snapshots/{snap}: it takes the
// snapshot, or returns the one already taken under that name, so that a call
// repeated after a failure takes no second one.
func (c csiAPI) putSnapshot(_ context.Context, req *http.Request, _ json.RawMessage) (any, error) {
	name, snap := req.PathValue("name"), req.PathValue("snap")
	if !snapshot.NamePattern.MatchString(snap) {
		return nil, badSnapshotName()
	}
	b, err := c.store(name)
	if err != nil {
		return nil, err
	}
	existing, err := c.held(snap)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.Volume != name {
		return nil, web.Conflict("snapshot %q already exists, of volume %q", snap, existing.Volume)
	}
	taken := snapshot.Snapshot{}
	if existing != nil {
		taken = existing.Snapshot
	} else if taken, err = c.wr.snapshots.Take(b, snapshot.KubernetesMark+snap); err != nil {
		return nil, err
	}
	return volumeSnapshotJSON{Name: snap, Volume: name, CreatedAt: taken.CreatedAt, SizeBytes: taken.SizeBytes}, nil
}

// deleteSnapshot answers DELETE /volumes/{name}/snapshots/{snap}. It only
// deletes a snapshot that Kubernetes took.
func (c csiAPI) deleteSnapshot(_ context.Context, req *http.Request, _ json.RawMessage) (any, error) {
	name, snap := req.PathValue("name"), req.PathValue("snap")
	if !snapshot.NamePattern.MatchString(snap) {
		return nil, badSnapshotName()
	}
	b, err := c.store(name)
	if err != nil {
		return nil, err
	}
	taken, err := c.held(snap)
	if err != nil {
		return nil, err
	}
	if taken == nil || taken.Volume != name {
		return nil, web.NotFound("snapshot")
	}
	if err := os.Remove(filepath.Join(snapshot.DirOf(b), taken.ID+".img")); err != nil {
		return nil, fmt.Errorf("delete snapshot %s of %s: %w", snap, name, err)
	}
	return struct{}{}, nil
}

// sourceImage returns the image of the snapshot a new volume starts from.
func (c csiAPI) sourceImage(source volumeSource) (snapshot.Image, error) {
	b, err := c.store(source.Volume)
	if err != nil {
		return snapshot.Image{}, err
	}
	id := source.Snapshot
	if snapshot.NamePattern.MatchString(id) {
		taken, err := c.held(id)
		if err != nil {
			return snapshot.Image{}, err
		}
		if taken == nil || taken.Volume != source.Volume {
			return snapshot.Image{}, web.NotFound("snapshot")
		}
		id = taken.ID
	}
	return snapshot.File(b, id)
}

// imageFromSnapshot creates the image of a new volume as a copy of a
// snapshot, which shares its data: the volume is thin, whatever was asked.
func (c csiAPI) imageFromSnapshot(file string, in volumeRequest) error {
	source, err := c.sourceImage(*in.Source)
	if err != nil {
		return err
	}
	if source.SizeBytes != in.SizeBytes {
		return web.BadRequest("a volume made from this snapshot has its size: ask for %d bytes, not %d", source.SizeBytes, in.SizeBytes)
	}
	if err := c.wr.snapshots.CheckRoom(strings.TrimSuffix(filepath.Base(file), ".img"), source.UsedBytes); err != nil {
		return err
	}
	err = c.wr.volume.Clone(source.File, file)
	if errors.Is(err, os.ErrExist) {
		return web.Conflict("an image named %s already exists", filepath.Base(file))
	}
	return err
}
