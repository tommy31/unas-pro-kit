package snapshot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// beforeStopKept is the number of snapshots taken at a stop of the NAS that
// each LUN keeps.
const beforeStopKept = 3

// Volume is what a snapshot asks of the volume that holds the LUN images.
type Volume interface {
	// FreeBytes returns the space a write can still use in dir.
	FreeBytes(dir string) (int64, error)
	// Clone creates dst as a copy of src that shares its data on disk.
	Clone(src, dst string) error
	// CloneOver gives the existing file dst the data of src.
	CloneOver(src, dst string) error
}

// Notifier tells the owner of the NAS that a scheduled snapshot was not taken.
type Notifier interface {
	// Raise sends the event of this id, with this text.
	Raise(id, body string)
}

// RestoreRequest is the body of POST /ext/luns/{id}/snapshots/{snap}/restore.
type RestoreRequest struct {
	Name         string   `json:"name"`
	HostGroupIDs []string `json:"hostGroupIds"`
}

// StopReport tells which LUNs got their snapshot at a stop of the NAS, and
// why the others did not.
type StopReport struct {
	Failed map[string]string `json:"failed"`
	Taken  []string          `json:"taken"`
}

// Service takes, lists, restores and deletes the snapshots, and follows
// their schedules. A change checks LIO and applies under the lock of the
// store, which the caller holds. A service that only reads needs LIO and
// Extents alone.
type Service struct {
	LIO *lio.Store
	// Dir is the directory of the LUN images.
	Dir    string
	Volume Volume
	// Space is the reserve of free space a new snapshot respects.
	Space *space.Service
	// LUNs creates the LUN of a restored snapshot.
	LUNs   *lun.Service
	Notify Notifier
	Now    func() time.Time
	// Extents reads where the data of a file is on its volume, to measure what the snapshots hold.
	Extents func(ctx context.Context, path string) ([]storage.Extent, error)
	// attempts is the last scheduled snapshot tried for each LUN.
	attempts map[string]attempt
}

// List returns the snapshots of the LUN with this identifier, oldest first.
func (s *Service) List(id string) ([]Snapshot, error) {
	stores, err := s.LIO.Backstores()
	if err != nil {
		return nil, fmt.Errorf("read backstores: %w", err)
	}
	b := lio.FindSerial(stores, id)
	if b == nil {
		return nil, web.NotFound("LUN")
	}
	return ListOf(*b)
}

// LUN returns the LUN with the given identifier. Snapshots are only
// taken of images kept in the LUN directory: elsewhere, the copy could land on
// another volume, or outside what this service may write.
func (s *Service) LUN(id string) (lio.Backstore, error) {
	stores, err := s.LIO.Backstores()
	if err != nil {
		return lio.Backstore{}, err
	}
	b := lio.FindSerial(stores, id)
	if b == nil {
		return lio.Backstore{}, web.NotFound("LUN")
	}
	if filepath.Dir(b.File) != filepath.Clean(s.Dir) {
		return lio.Backstore{}, web.Conflict("the image of %q is outside %s: it cannot be snapshotted", b.Name, s.Dir)
	}
	return *b, nil
}

// CheckRoom refuses a copy that shares its data with an image when the volume
// is under its reserve, or could not hold a full rewrite of that data. Every
// write to shared data takes new space, and a LUN that runs out of space
// fails its host. The check holds when it is made: it reserves nothing.
func (s *Service) CheckRoom(name string, used int64) error {
	if err := s.Space.Check(s.Dir); err != nil {
		return err
	}
	free, err := s.Volume.FreeBytes(s.Dir)
	if err != nil {
		return err
	}
	if free < used {
		return web.Conflict("not enough free space to keep a copy of %q: it holds %d bytes, %d are free", name, used, free)
	}
	return nil
}

// Create takes a snapshot of a LUN by hand.
func (s *Service) Create(id string) (Snapshot, error) {
	b, err := s.LUN(id)
	if err != nil {
		return Snapshot{}, err
	}
	return s.take(b, false)
}

// take copies the image of a LUN as it is now, by hand or for a schedule.
// The copy is what a host would find after a power cut at that instant: file
// systems recover from it, an application that keeps data in memory may not.
func (s *Service) take(b lio.Backstore, scheduled bool) (Snapshot, error) {
	if scheduled {
		return s.Take(b, ScheduledSuffix)
	}
	return s.Take(b, "")
}

// Take takes a snapshot whose identifier ends with suffix, which tells
// what took it.
func (s *Service) Take(b lio.Backstore, suffix string) (Snapshot, error) {
	if err := s.CheckRoom(b.Name, b.UsedBytes); err != nil {
		return Snapshot{}, err
	}
	dir := DirOf(b)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Snapshot{}, fmt.Errorf("snapshot directory of %s: %w", b.Name, err)
	}
	created := s.Now().UTC().Truncate(time.Second)
	id := created.Format(Layout) + suffix
	err := s.Volume.Clone(b.File, filepath.Join(dir, id+".img"))
	if errors.Is(err, os.ErrExist) {
		return Snapshot{}, web.Conflict("a snapshot of %q was already taken this second", b.Name)
	}
	if err != nil {
		return Snapshot{}, err
	}
	taken, _ := ReadID(id)
	taken.SizeBytes = b.SizeBytes
	return taken, nil
}

// CheckNotHeld refuses to delete a LUN whose snapshots a cluster still holds.
func (s *Service) CheckNotHeld(b lio.Backstore) error {
	held, err := heldByKubernetes(b)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		return web.Conflict("%q has %d snapshots taken by Kubernetes (%s): delete their VolumeSnapshot first", b.Name, len(held), strings.Join(held, ", "))
	}
	return nil
}

// Remove deletes every snapshot of a LUN that is deleted, but those a cluster took.
func (s *Service) Remove(b lio.Backstore) error {
	_, err := removeAll(b)
	return err
}

// Delete removes one snapshot of a LUN. One that Kubernetes took is left to it.
func (s *Service) Delete(id, snap string) error {
	b, err := s.LUN(id)
	if err != nil {
		return err
	}
	image, err := File(b, snap)
	if err != nil {
		return err
	}
	if _, held, byKubernetes := strings.Cut(snap, KubernetesMark); byKubernetes {
		return web.Conflict("this snapshot was taken by Kubernetes: delete its VolumeSnapshot, %s", held)
	}
	if err := os.Remove(image.File); err != nil {
		return fmt.Errorf("delete snapshot %s of %s: %w", snap, b.Name, err)
	}
	return nil
}

// DeleteAll deletes every snapshot of a LUN, taken by hand, by its schedule
// or at a stop of the NAS, then their directory, and returns how many. Those
// a cluster took, the LUN and its schedule stay.
func (s *Service) DeleteAll(id string) (int, error) {
	b, err := s.LUN(id)
	if err != nil {
		return 0, err
	}
	return removeAll(b)
}

// Restore creates a new LUN from the snapshot and leaves the original as it
// is. The new LUN has its own serial number, so a host sees a different disk;
// the file system inside keeps the identifier of the original.
func (s *Service) Restore(ctx context.Context, id, snap string, in RestoreRequest) (lun.LUN, error) {
	if !lun.NamePattern.MatchString(in.Name) {
		return lun.LUN{}, web.BadRequest("name: 1 to 63 letters, digits, '_', '.' or '-', starting with a letter or digit")
	}
	b, err := s.LUN(id)
	if err != nil {
		return lun.LUN{}, err
	}
	source, err := File(b, snap)
	if err != nil {
		return lun.LUN{}, err
	}
	iqns, err := s.NewLUNTargets(in)
	if err != nil {
		return lun.LUN{}, err
	}
	if err := s.CheckRoom(in.Name, source.UsedBytes); err != nil {
		return lun.LUN{}, err
	}
	file := filepath.Join(s.Dir, in.Name+".img")
	if err := s.Volume.Clone(source.File, file); errors.Is(err, os.ErrExist) {
		return lun.LUN{}, web.Conflict("an image named %s already exists", filepath.Base(file))
	} else if err != nil {
		return lun.LUN{}, err
	}
	params := map[string]any{"name": in.Name, "file": file, "size": source.SizeBytes, "write_back": b.WriteCache, "targets": iqns}
	if err := s.LIO.Apply(ctx, "create_lun", params); err != nil {
		s.LUNs.DiscardImage(file)
		return lun.LUN{}, err
	}
	return s.LUNs.Find(in.Name)
}

// NewLUNTargets checks that the name of a restored LUN is free and resolves
// the host groups that will export it.
func (s *Service) NewLUNTargets(in RestoreRequest) ([]string, error) {
	state, err := s.LIO.State()
	if err != nil {
		return nil, err
	}
	for _, b := range state.Stores {
		if b.Name == in.Name {
			return nil, web.Conflict("a LUN named %q already exists", in.Name)
		}
	}
	return lun.TargetIQNs(in.HostGroupIDs, state.Targets)
}

// Revert gives the LUN the data of the snapshot. The LUN keeps its serial
// number, its host groups, its snapshots and its schedule, so a host finds
// the same disk. What the LUN held is kept as a new snapshot, which is
// returned, or nil when the volume was too full to keep one.
//
// A host that has the LUN mounted would go on writing what it remembers of
// the old data: the revert is refused while a host is connected. Disconnecting
// the hosts, and keeping them so until the answer, is left to the person.
func (s *Service) Revert(id, snap string) (*Snapshot, error) {
	b, err := s.LUN(id)
	if err != nil {
		return nil, err
	}
	source, err := File(b, snap)
	if err != nil {
		return nil, err
	}
	if source.SizeBytes != b.SizeBytes {
		return nil, web.Conflict("snapshot %s has not the size of %q: %d bytes for %d", snap, b.Name, source.SizeBytes, b.SizeBytes)
	}
	if err := s.checkNoHost(b.Name); err != nil {
		return nil, err
	}
	kept, err := s.keepBeforeRevert(b, source)
	if err != nil {
		return nil, err
	}
	if err := s.Volume.CloneOver(source.File, b.File); err != nil {
		return nil, err
	}
	return kept, nil
}

// keepBeforeRevert takes the snapshot that lets a revert be undone. Under the
// blocking threshold of the reserve it takes none: a revert is how a volume
// that is filling up gets its space back, so it is not refused.
func (s *Service) keepBeforeRevert(b lio.Backstore, source Image) (*Snapshot, error) {
	room, err := s.Space.Of(s.Dir)
	if err != nil {
		return nil, err
	}
	if room.State == space.Blocked {
		slog.Warn("revert without a safety snapshot: the volume is under its reserve", "lun", b.Name, "reservePercent", room.BlockPercent)
		return nil, nil
	}
	if err := s.CheckRoom(b.Name, source.UsedBytes); err != nil {
		return nil, err
	}
	kept, err := s.take(b, false)
	if err != nil {
		return nil, err
	}
	return &kept, nil
}

// checkNoHost refuses when a host is connected to a target that exports a
// LUN. LIO tells the sessions of a target, not the LUNs they use: a host
// connected for another LUN of the target is refused too.
func (s *Service) checkNoHost(name string) error {
	targets, err := s.LIO.Targets()
	if err != nil {
		return err
	}
	for _, t := range targets {
		if hosts := hostgroup.ActiveHosts(t); slices.Contains(t.Backstores, name) && len(hosts) > 0 {
			return web.Conflict("LUN %q is in use by %s: unmount and disconnect it first", name, strings.Join(hosts, ", "))
		}
	}
	return nil
}

// BeforeStop takes a snapshot of every LUN when the NAS stops: a restart or
// an update that breaks something then leaves, for every LUN, the data it
// held just before. A LUN whose snapshot fails does not stop the others.
func (s *Service) BeforeStop() (StopReport, error) {
	stores, err := s.LIO.Backstores()
	if err != nil {
		return StopReport{}, err
	}
	taken, failed := []string{}, map[string]string{}
	for _, b := range stores {
		if filepath.Dir(b.File) != filepath.Clean(s.Dir) {
			continue
		}
		if err := s.keepBeforeStop(b); err != nil {
			slog.Error("snapshot before the stop failed", "lun", b.Name, "err", err)
			failed[b.Name] = err.Error()
			continue
		}
		taken = append(taken, b.Name)
	}
	return StopReport{Failed: failed, Taken: taken}, nil
}

// keepBeforeStop takes the snapshot of one LUN at a stop of the NAS, then
// deletes those of earlier stops beyond the ones to keep.
func (s *Service) keepBeforeStop(b lio.Backstore) error {
	if _, err := s.Take(b, BeforeStopSuffix); err != nil {
		return err
	}
	all, err := ListOf(b)
	if err != nil {
		return err
	}
	stops := []Snapshot{}
	for _, snap := range all {
		if snap.BeforeStop {
			stops = append(stops, snap)
		}
	}
	for _, old := range stops[:max(0, len(stops)-beforeStopKept)] {
		if err := os.Remove(filepath.Join(DirOf(b), old.ID+".img")); err != nil {
			return fmt.Errorf("delete the snapshot %s of %s: %w", old.ID, b.Name, err)
		}
	}
	return nil
}
