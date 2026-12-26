package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	snapshotsRoute = apiPrefix + "ext/luns/{id}/snapshots"
	snapshotRoute  = snapshotsRoute + "/{snap}"
	restoreRoute   = snapshotRoute + "/restore"
	revertRoute    = snapshotRoute + "/revert"
	// snapshotDir sits in the LUN directory, so that a snapshot shares the
	// extents of its LUN and inherits the no-copy-on-write attribute.
	snapshotDir    = ".snapshots"
	snapshotLayout = "20060102T150405Z"
	// snapshotTimeout bounds the answer to one snapshot call: a clone is
	// quick, but it first waits for the pending writes of a busy LUN to reach
	// the disk. It stays under the 60 seconds nginx waits for an answer.
	snapshotTimeout = 55 * time.Second
	ficlone         = 0x40049409 // FICLONE on Linux
)

// kubernetesMark comes before the name Kubernetes gave to a snapshot, in the
// identifier of that snapshot.
const kubernetesMark = "-k8s-"

var (
	// The token of the driver only reaches snapshots named like those of the
	// Kubernetes snapshotter.
	snapshotNamePattern = regexp.MustCompile(`^snapshot-[a-z0-9-]{1,59}$`)
	snapshotIDPattern   = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z(` + scheduledSuffix + `|` + beforeStopSuffix + `|` + kubernetesMark + `snapshot-[a-z0-9-]{1,59})?$`)
)

// snapshotJSON is one point-in-time copy of a LUN image. Scheduled tells
// whether a schedule took it, BeforeStop whether the stop of the NAS did,
// and Kubernetes the name of the one a cluster took: what took a snapshot
// may delete it.
type snapshotJSON struct {
	ID         string    `json:"id"`
	CreatedAt  time.Time `json:"createdAt"`
	SizeBytes  int64     `json:"sizeBytes"`
	Scheduled  bool      `json:"scheduled"`
	BeforeStop bool      `json:"beforeStop,omitempty"`
	Kubernetes string    `json:"kubernetes,omitempty"`
}

// readSnapshotID tells when a snapshot was taken, and by what, from its
// identifier. It refuses the name of a file that is not a snapshot.
func readSnapshotID(id string) (snapshotJSON, bool) {
	stamp, held, byKubernetes := strings.Cut(id, kubernetesMark)
	stamp, scheduled := strings.CutSuffix(stamp, scheduledSuffix)
	stamp, beforeStop := strings.CutSuffix(stamp, beforeStopSuffix)
	created, err := time.Parse(snapshotLayout, stamp)
	if err != nil || (byKubernetes && !snapshotNamePattern.MatchString(held)) {
		return snapshotJSON{}, false
	}
	return snapshotJSON{ID: id, CreatedAt: created, Scheduled: scheduled, BeforeStop: beforeStop, Kubernetes: held}, true
}

// snapshotImage is the image file of one snapshot.
type snapshotImage struct {
	File      string
	SizeBytes int64
	UsedBytes int64
}

// restoreRequest is the body of POST /ext/luns/{id}/snapshots/{snap}/restore.
type restoreRequest struct {
	Name         string   `json:"name"`
	HostGroupIDs []string `json:"hostGroupIds"`
}

// reflinkCopy creates dst as a copy of src that shares its data on disk: it
// takes no space and no time, whatever the size. Both files must be on the
// same btrfs volume. The pending writes of src are on disk before it returns.
func reflinkCopy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	defer out.Close()
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ficlone, in.Fd()); errno != 0 {
		err = fmt.Errorf("clone %s to %s: %w", src, dst, errno)
	} else {
		err = out.Sync()
	}
	if err != nil {
		if removeErr := os.Remove(dst); removeErr != nil {
			log.Printf("ERROR incomplete copy %s left behind: %v", dst, removeErr)
		}
	}
	return err
}

// reflinkOver gives the existing file dst the data of src, which it then
// shares on disk. Both files must be on the same btrfs volume. Either dst
// holds all the data of src, or it is left as it was.
func reflinkOver(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", dst, err)
	}
	defer out.Close()
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ficlone, in.Fd()); errno != 0 {
		return fmt.Errorf("clone %s over %s: %w", src, dst, errno)
	}
	return out.Sync()
}

// snapshotsOf returns the directory that holds the snapshots of a LUN.
func snapshotsOf(b backstore) string {
	return filepath.Join(filepath.Dir(b.File), snapshotDir, b.Name)
}

// listSnapshots returns the snapshots of a LUN, oldest first. A LUN that was
// never snapshotted has no directory and no snapshot.
func listSnapshots(b backstore) ([]snapshotJSON, error) {
	entries, err := os.ReadDir(snapshotsOf(b))
	if errors.Is(err, os.ErrNotExist) {
		return []snapshotJSON{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list snapshots of %s: %w", b.Name, err)
	}
	list := []snapshotJSON{}
	for _, e := range entries {
		id, isImage := strings.CutSuffix(e.Name(), ".img")
		snap, ours := readSnapshotID(id)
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

// getSnapshots answers GET /ext/luns/{id}/snapshots.
func (a api) getSnapshots(w http.ResponseWriter, req *http.Request) {
	stores, err := a.lio.backstores()
	if err != nil {
		internalError(w, "read backstores", err)
		return
	}
	for _, b := range stores {
		if b.Serial != req.PathValue("id") {
			continue
		}
		list, err := listSnapshots(b)
		if err != nil {
			internalError(w, "list snapshots", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string][]snapshotJSON{"snapshots": list})
		return
	}
	writeError(w, http.StatusNotFound, "ErrNotFound", "no LUN with this identifier")
}

// slow gives a snapshot call the time it may need, beyond the write timeout
// of the server.
func slow(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(snapshotTimeout)); err != nil {
			internalError(w, "extend the answer deadline", err)
			return
		}
		next(w, req)
	}
}

// onSnapshot serves a change that concerns one snapshot, named in the path.
func (wr *writer) onSnapshot(do func(snap string) change) http.HandlerFunc {
	return slow(func(w http.ResponseWriter, req *http.Request) {
		wr.handle(do(req.PathValue("snap")))(w, req)
	})
}

// snapshotRoutes registers the snapshot changes and the snapshot schedules.
func (wr *writer) snapshotRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+snapshotsRoute, slow(wr.handle(wr.createSnapshot)))
	mux.HandleFunc("DELETE "+snapshotsRoute, slow(wr.handle(wr.deleteSnapshots)))
	mux.HandleFunc("DELETE "+snapshotRoute, wr.onSnapshot(wr.deleteSnapshot))
	mux.HandleFunc("POST "+restoreRoute, wr.onSnapshot(wr.restoreSnapshot))
	mux.HandleFunc("POST "+revertRoute, wr.onSnapshot(wr.revertSnapshot))
	mux.HandleFunc("GET "+scheduleRoute, wr.getSchedule)
	mux.HandleFunc("PATCH "+scheduleRoute, wr.handle(wr.setSchedule))
}

// lunInDir returns the LUN with the given identifier. Snapshots are only
// taken of images kept in the LUN directory: elsewhere, the copy could land on
// another volume, or outside what this service may write.
func (wr *writer) lunInDir(id string) (backstore, error) {
	stores, err := wr.read.lio.backstores()
	if err != nil {
		return backstore{}, err
	}
	for _, b := range stores {
		if b.Serial != id {
			continue
		}
		if filepath.Dir(b.File) != filepath.Clean(wr.lunDir) {
			return backstore{}, conflict("the image of %q is outside %s: it cannot be snapshotted", b.Name, wr.lunDir)
		}
		return b, nil
	}
	return backstore{}, notFound("LUN")
}

// checkRoom refuses a copy that shares its data with an image when the volume
// is under its reserve, or could not hold a full rewrite of that data. Every
// write to shared data takes new space, and a LUN that runs out of space
// fails its host. The check holds when it is made: it reserves nothing.
func (wr *writer) checkRoom(name string, used int64) error {
	if err := wr.checkReserve(wr.lunDir); err != nil {
		return err
	}
	free, err := wr.free(wr.lunDir)
	if err != nil {
		return err
	}
	if free < used {
		return conflict("not enough free space to keep a copy of %q: it holds %d bytes, %d are free", name, used, free)
	}
	return nil
}

// createSnapshot answers POST /ext/luns/{id}/snapshots.
func (wr *writer) createSnapshot(_ context.Context, id string, _ json.RawMessage) (any, error) {
	b, err := wr.lunInDir(id)
	if err != nil {
		return nil, err
	}
	taken, err := wr.snapshot(b, false)
	if err != nil {
		return nil, err
	}
	return taken, nil
}

// snapshot copies the image of a LUN as it is now, by hand or for a schedule.
// The copy is what a host would find after a power cut at that instant: file
// systems recover from it, an application that keeps data in memory may not.
func (wr *writer) snapshot(b backstore, scheduled bool) (snapshotJSON, error) {
	if scheduled {
		return wr.snapshotAs(b, scheduledSuffix)
	}
	return wr.snapshotAs(b, "")
}

// snapshotAs takes a snapshot whose identifier ends with suffix, which tells
// what took it.
func (wr *writer) snapshotAs(b backstore, suffix string) (snapshotJSON, error) {
	if err := wr.checkRoom(b.Name, b.UsedBytes); err != nil {
		return snapshotJSON{}, err
	}
	dir := snapshotsOf(b)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return snapshotJSON{}, fmt.Errorf("snapshot directory of %s: %w", b.Name, err)
	}
	created := wr.now().UTC().Truncate(time.Second)
	id := created.Format(snapshotLayout) + suffix
	err := wr.clone(b.File, filepath.Join(dir, id+".img"))
	if errors.Is(err, os.ErrExist) {
		return snapshotJSON{}, conflict("a snapshot of %q was already taken this second", b.Name)
	}
	if err != nil {
		return snapshotJSON{}, err
	}
	taken, _ := readSnapshotID(id)
	taken.SizeBytes = b.SizeBytes
	return taken, nil
}

// heldByKubernetes returns the names of the snapshots of a LUN that a
// cluster took. Only that cluster deletes them: it would otherwise go on
// offering a snapshot that is gone.
func heldByKubernetes(b backstore) ([]string, error) {
	all, err := listSnapshots(b)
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

// checkNotHeld refuses to delete a LUN whose snapshots a cluster still holds.
func checkNotHeld(b backstore) error {
	held, err := heldByKubernetes(b)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		return conflict("%q has %d snapshots taken by Kubernetes (%s): delete their VolumeSnapshot first", b.Name, len(held), strings.Join(held, ", "))
	}
	return nil
}

// snapshotFile returns the image of one snapshot of a LUN, which must exist.
func snapshotFile(b backstore, snap string) (snapshotImage, error) {
	if !snapshotIDPattern.MatchString(snap) {
		return snapshotImage{}, badRequest("snapshot identifier must look like 20261224T143501Z")
	}
	image := snapshotImage{File: filepath.Join(snapshotsOf(b), snap+".img")}
	info, err := os.Stat(image.File)
	if errors.Is(err, os.ErrNotExist) {
		return image, notFound("snapshot")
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

// deleteSnapshot answers DELETE /ext/luns/{id}/snapshots/{snap}.
func (wr *writer) deleteSnapshot(snap string) change {
	return func(_ context.Context, id string, _ json.RawMessage) (any, error) {
		b, err := wr.lunInDir(id)
		if err != nil {
			return nil, err
		}
		image, err := snapshotFile(b, snap)
		if err != nil {
			return nil, err
		}
		if _, held, byKubernetes := strings.Cut(snap, kubernetesMark); byKubernetes {
			return nil, conflict("this snapshot was taken by Kubernetes: delete its VolumeSnapshot, %s", held)
		}
		if err := os.Remove(image.File); err != nil {
			return nil, fmt.Errorf("delete snapshot %s of %s: %w", snap, b.Name, err)
		}
		return struct{}{}, nil
	}
}

// deleteSnapshots answers DELETE /ext/luns/{id}/snapshots: it deletes every
// snapshot of a LUN, taken by hand, by its schedule or at a stop of the NAS,
// then their directory. Those a cluster took, the LUN and its schedule stay.
func (wr *writer) deleteSnapshots(_ context.Context, id string, _ json.RawMessage) (any, error) {
	b, err := wr.lunInDir(id)
	if err != nil {
		return nil, err
	}
	deleted, err := removeSnapshots(b)
	if err != nil {
		return nil, err
	}
	return map[string]int{"deleted": deleted}, nil
}

// removeSnapshots deletes every snapshot of a LUN but those a cluster took,
// then their directory, and returns how many it deleted.
func removeSnapshots(b backstore) (int, error) {
	all, err := listSnapshots(b)
	if err != nil {
		return 0, err
	}
	dir, deleted := snapshotsOf(b), 0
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
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) {
		return 0, fmt.Errorf("remove the snapshot directory of %s: %w", b.Name, err)
	}
	return deleted, nil
}

// restoreSnapshot answers POST /ext/luns/{id}/snapshots/{snap}/restore: it
// creates a new LUN from the snapshot and leaves the original as it is. The
// new LUN has its own serial number, so a host sees a different disk; the
// file system inside keeps the identifier of the original.
func (wr *writer) restoreSnapshot(snap string) change {
	return func(ctx context.Context, id string, body json.RawMessage) (any, error) {
		var in restoreRequest
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, badRequest("body: %v", err)
		}
		if !lunNamePattern.MatchString(in.Name) {
			return nil, badRequest("name: 1 to 63 letters, digits, '_', '.' or '-', starting with a letter or digit")
		}
		b, err := wr.lunInDir(id)
		if err != nil {
			return nil, err
		}
		source, err := snapshotFile(b, snap)
		if err != nil {
			return nil, err
		}
		iqns, err := wr.newLUNTargets(in)
		if err != nil {
			return nil, err
		}
		if err := wr.checkRoom(in.Name, source.UsedBytes); err != nil {
			return nil, err
		}
		file := filepath.Join(wr.lunDir, in.Name+".img")
		if err := wr.clone(source.File, file); errors.Is(err, os.ErrExist) {
			return nil, conflict("an image named %s already exists", filepath.Base(file))
		} else if err != nil {
			return nil, err
		}
		params := map[string]any{"name": in.Name, "file": file, "size": source.SizeBytes, "write_back": b.WriteCache, "targets": iqns}
		if err := wr.lio.apply(ctx, "create_lun", params); err != nil {
			wr.discardImage(file)
			return nil, err
		}
		return wr.findLUN(in.Name)
	}
}

// newLUNTargets checks that the name of a restored LUN is free and resolves
// the host groups that will export it.
func (wr *writer) newLUNTargets(in restoreRequest) ([]string, error) {
	state, err := wr.state()
	if err != nil {
		return nil, err
	}
	for _, b := range state.stores {
		if b.Name == in.Name {
			return nil, conflict("a LUN named %q already exists", in.Name)
		}
	}
	return targetIQNs(in.HostGroupIDs, state.targets)
}

// revertSnapshot answers POST /ext/luns/{id}/snapshots/{snap}/revert: it gives
// the LUN the data of the snapshot. The LUN keeps its serial number, its host
// groups, its snapshots and its schedule, so a host finds the same disk. What
// the LUN held is kept as a new snapshot, named in the answer.
//
// A host that has the LUN mounted would go on writing what it remembers of
// the old data: the revert is refused while a host is connected. Disconnecting
// the hosts, and keeping them so until the answer, is left to the person.
func (wr *writer) revertSnapshot(snap string) change {
	return func(_ context.Context, id string, _ json.RawMessage) (any, error) {
		b, err := wr.lunInDir(id)
		if err != nil {
			return nil, err
		}
		source, err := snapshotFile(b, snap)
		if err != nil {
			return nil, err
		}
		if source.SizeBytes != b.SizeBytes {
			return nil, conflict("snapshot %s has not the size of %q: %d bytes for %d", snap, b.Name, source.SizeBytes, b.SizeBytes)
		}
		if err := wr.checkNoHost(b.Name); err != nil {
			return nil, err
		}
		kept, err := wr.keepBeforeRevert(b, source)
		if err != nil {
			return nil, err
		}
		if err := wr.overwrite(source.File, b.File); err != nil {
			return nil, err
		}
		return map[string]*snapshotJSON{"kept": kept}, nil
	}
}

// keepBeforeRevert takes the snapshot that lets a revert be undone. Under the
// blocking threshold of the reserve it takes none: a revert is how a volume
// that is filling up gets its space back, so it is not refused.
func (wr *writer) keepBeforeRevert(b backstore, source snapshotImage) (*snapshotJSON, error) {
	space, err := wr.space(wr.lunDir)
	if err != nil {
		return nil, err
	}
	if space.State == spaceBlocked {
		log.Printf("WARNING revert of %s without a safety snapshot: the volume is under its reserve of %d%%", b.Name, space.BlockPercent)
		return nil, nil
	}
	if err := wr.checkRoom(b.Name, source.UsedBytes); err != nil {
		return nil, err
	}
	kept, err := wr.snapshot(b, false)
	if err != nil {
		return nil, err
	}
	return &kept, nil
}

// checkNoHost refuses when a host is connected to a target that exports a
// LUN. LIO tells the sessions of a target, not the LUNs they use: a host
// connected for another LUN of the target is refused too.
func (wr *writer) checkNoHost(name string) error {
	targets, err := wr.read.lio.targets()
	if err != nil {
		return err
	}
	for _, t := range targets {
		if hosts := activeHosts(t); contains(t.Backstores, name) && len(hosts) > 0 {
			return conflict("LUN %q is in use by %s: unmount and disconnect it first", name, strings.Join(hosts, ", "))
		}
	}
	return nil
}

const (
	beforeStopRoute = apiPrefix + "ext/snapshots/before-stop"
	// beforeStopKept is the number of snapshots taken at a stop of the NAS
	// that each LUN keeps.
	beforeStopKept = 3
)

// snapshotBeforeStop answers POST /ext/snapshots/before-stop, which the NAS
// calls when it stops: a restart or an update that breaks something then
// leaves, for every LUN, the data it held just before. A LUN whose snapshot
// fails does not stop the others.
func (wr *writer) snapshotBeforeStop(_ context.Context, _ string, _ json.RawMessage) (any, error) {
	stores, err := wr.read.lio.backstores()
	if err != nil {
		return nil, err
	}
	taken, failed := []string{}, map[string]string{}
	for _, b := range stores {
		if filepath.Dir(b.File) != filepath.Clean(wr.lunDir) {
			continue
		}
		if err := wr.keepBeforeStop(b); err != nil {
			log.Printf("ERROR snapshot of %s before the stop: %v", b.Name, err)
			failed[b.Name] = err.Error()
			continue
		}
		taken = append(taken, b.Name)
	}
	return map[string]any{"taken": taken, "failed": failed}, nil
}

// keepBeforeStop takes the snapshot of one LUN at a stop of the NAS, then
// deletes those of earlier stops beyond the ones to keep.
func (wr *writer) keepBeforeStop(b backstore) error {
	if _, err := wr.snapshotAs(b, beforeStopSuffix); err != nil {
		return err
	}
	all, err := listSnapshots(b)
	if err != nil {
		return err
	}
	stops := []snapshotJSON{}
	for _, snap := range all {
		if snap.BeforeStop {
			stops = append(stops, snap)
		}
	}
	for _, old := range stops[:max(0, len(stops)-beforeStopKept)] {
		if err := os.Remove(filepath.Join(snapshotsOf(b), old.ID+".img")); err != nil {
			return fmt.Errorf("delete the snapshot %s of %s: %w", old.ID, b.Name, err)
		}
	}
	return nil
}
