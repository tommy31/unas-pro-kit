// Package snapshot keeps point-in-time copies of the LUN images: taken by
// hand, by a schedule, at a stop of the NAS or by Kubernetes. A snapshot is
// a file that shares its data with the image, in a directory next to it.
package snapshot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	// Dir sits in the LUN directory, so that a snapshot shares the extents of
	// its LUN and inherits the no-copy-on-write attribute.
	Dir = ".snapshots"
	// Layout is the instant at the start of the identifier of a snapshot.
	Layout = "20060102T150405Z"
	// ScheduledSuffix ends the identifier of a snapshot taken by a schedule:
	// only those are deleted to make room for newer ones.
	ScheduledSuffix = "-auto"
	// BeforeStopSuffix ends the identifier of a snapshot taken at a stop of the NAS.
	BeforeStopSuffix = "-stop"
	// KubernetesMark comes before the name Kubernetes gave to a snapshot, in
	// the identifier of that snapshot.
	KubernetesMark = "-k8s-"
)

var (
	// NamePattern is the form of the names of the Kubernetes snapshotter: the
	// token of the driver only reaches snapshots named so.
	NamePattern = regexp.MustCompile(`^snapshot-[a-z0-9-]{1,59}$`)
	idPattern   = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z(` + ScheduledSuffix + `|` + BeforeStopSuffix + `|` + KubernetesMark + `snapshot-[a-z0-9-]{1,59})?$`)
)

// Snapshot is one point-in-time copy of a LUN image. Scheduled tells
// whether a schedule took it, BeforeStop whether the stop of the NAS did,
// and Kubernetes the name of the one a cluster took: what took a snapshot
// may delete it.
type Snapshot struct {
	ID         string    `json:"id"`
	CreatedAt  time.Time `json:"createdAt"`
	SizeBytes  int64     `json:"sizeBytes"`
	Scheduled  bool      `json:"scheduled"`
	BeforeStop bool      `json:"beforeStop,omitempty"`
	Kubernetes string    `json:"kubernetes,omitempty"`
}

// ReadID tells when a snapshot was taken, and by what, from its
// identifier. It refuses the name of a file that is not a snapshot.
func ReadID(id string) (Snapshot, bool) {
	stamp, held, byKubernetes := strings.Cut(id, KubernetesMark)
	stamp, scheduled := strings.CutSuffix(stamp, ScheduledSuffix)
	stamp, beforeStop := strings.CutSuffix(stamp, BeforeStopSuffix)
	created, err := time.Parse(Layout, stamp)
	if err != nil || (byKubernetes && !NamePattern.MatchString(held)) {
		return Snapshot{}, false
	}
	return Snapshot{ID: id, CreatedAt: created, Scheduled: scheduled, BeforeStop: beforeStop, Kubernetes: held}, true
}

// Image is the image file of one snapshot.
type Image struct {
	File      string
	SizeBytes int64
	UsedBytes int64
}

// DirOf returns the directory that holds the snapshots of a LUN.
func DirOf(b lio.Backstore) string {
	return filepath.Join(filepath.Dir(b.File), Dir, b.Name)
}

// ListOf returns the snapshots of a LUN, oldest first. A LUN that was
// never snapshotted has no directory and no snapshot.
func ListOf(b lio.Backstore) ([]Snapshot, error) {
	entries, err := os.ReadDir(DirOf(b))
	if errors.Is(err, os.ErrNotExist) {
		return []Snapshot{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list snapshots of %s: %w", b.Name, err)
	}
	list := []Snapshot{}
	for _, e := range entries {
		id, isImage := strings.CutSuffix(e.Name(), ".img")
		snap, ours := ReadID(id)
		if !isImage || !ours {
			continue // not one of ours: never listed, never deleted
		}
		info, err := e.Info()
		if err != nil {
			return nil, fmt.Errorf("snapshot %s of %s: %w", id, b.Name, err)
		}
		snap.SizeBytes = info.Size()
		list = append(list, snap)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list, nil
}

// heldByKubernetes returns the names of the snapshots of a LUN that a
// cluster took. Only that cluster deletes them: it would otherwise go on
// offering a snapshot that is gone.
func heldByKubernetes(b lio.Backstore) ([]string, error) {
	all, err := ListOf(b)
	if err != nil {
		return nil, err
	}
	held := []string{}
	for _, snap := range all {
		if snap.Kubernetes != "" {
			held = append(held, snap.Kubernetes)
		}
	}
	return held, nil
}

// File returns the image of one snapshot of a LUN, which must exist.
func File(b lio.Backstore, snap string) (Image, error) {
	if !idPattern.MatchString(snap) {
		return Image{}, web.BadRequest("snapshot identifier must look like 20261224T143501Z")
	}
	image := Image{File: filepath.Join(DirOf(b), snap+".img")}
	info, err := os.Stat(image.File)
	if errors.Is(err, os.ErrNotExist) {
		return image, web.NotFound("snapshot")
	}
	if err != nil {
		return image, fmt.Errorf("snapshot %s of %s: %w", snap, b.Name, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return image, fmt.Errorf("snapshot %s of %s: no block count", snap, b.Name)
	}
	image.SizeBytes, image.UsedBytes = info.Size(), int64(stat.Blocks)*512
	return image, nil
}

// removeAll deletes every snapshot of a LUN but those a cluster took,
// then their directory, and returns how many it deleted.
func removeAll(b lio.Backstore) (int, error) {
	all, err := ListOf(b)
	if err != nil {
		return 0, err
	}
	dir, deleted := DirOf(b), 0
	for _, snap := range all {
		if snap.Kubernetes != "" {
			continue
		}
		if err := os.Remove(filepath.Join(dir, snap.ID+".img")); err != nil {
			return 0, fmt.Errorf("delete snapshot %s of %s: %w", snap.ID, b.Name, err)
		}
		deleted++
	}
	// A directory that still holds files is left with them.
	err = os.Remove(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ENOTEMPTY) {
		return 0, fmt.Errorf("remove the snapshot directory of %s: %w", b.Name, err)
	}
	return deleted, nil
}
