package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	copyChunk     = 4 << 20
	backupCloneID = ".backup-"
)

// backupPlace is where one run of a task writes: the image of the LUN as it
// is frozen for the run, and the folder of the shared drive that receives it.
type backupPlace struct {
	lun    lio.Backstore
	frozen string
	dir    string
	stamp  time.Time
}

// start freezes the LUN of a task and starts its copy, when no other copy is
// in progress. The lock of the writer is held. Slot is the instant of the
// schedule the run answers, zero for a run asked by hand.
func (b *Service) start(t backupTask, slot time.Time) error {
	if b.job != nil {
		return web.Conflict("another backup is running: wait for it or cancel it")
	}
	lun, err := b.Snapshots.LUN(t.LunID)
	if err != nil {
		return err
	}
	folder, err := b.folder(t.Share, t.Folder)
	if err != nil {
		return err
	}
	data := filepath.Join(b.SharesDir, t.Share, shareDataDir)
	if err := b.checkRoomIn(data, lun); err != nil {
		return err
	}
	if err := b.Snapshots.CheckRoom(lun.Name, lun.UsedBytes); err != nil {
		return err
	}
	place := backupPlace{
		lun: lun, stamp: b.Now().UTC().Truncate(time.Second),
		frozen: filepath.Join(snapshot.DirOf(lun), backupCloneID+t.ID+".img"),
		dir:    filepath.Join(folder, lun.Name),
	}
	if err := b.freeze(place); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(b.Work, backupCopyDeadline)
	job := &backupJob{task: t.ID, started: b.Now(), total: lun.UsedBytes, cancel: cancel}
	b.job = job
	b.jobs.Add(1)
	go func() {
		defer b.jobs.Done()
		defer cancel()
		run := b.finish(ctx, job, t, place)
		run.Slot = slot
		b.record(t.ID, run)
	}()
	return nil
}

// checkRoomIn refuses a copy the shared drive could not hold, or that would
// be written under its reserve.
func (b *Service) checkRoomIn(data string, lun lio.Backstore) error {
	if err := b.Space.Check(data); err != nil {
		return err
	}
	free, err := b.Volume.FreeBytes(data)
	if err != nil {
		return err
	}
	if free < lun.UsedBytes {
		return web.Conflict("not enough free space in the shared drive for a copy of %q: it holds %d bytes, %d are free", lun.Name, lun.UsedBytes, free)
	}
	return nil
}

// freeze clones the image of the LUN as it is now, in a file the snapshot
// list never shows. A clone left by a run that was killed is replaced.
func (b *Service) freeze(place backupPlace) error {
	if err := os.MkdirAll(filepath.Dir(place.frozen), 0o700); err != nil {
		return fmt.Errorf("snapshot directory of %s: %w", place.lun.Name, err)
	}
	if err := os.Remove(place.frozen); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the copy left by an earlier backup of %s: %w", place.lun.Name, err)
	}
	return b.Volume.Clone(place.lun.File, place.frozen)
}

// finish copies the frozen image to the shared drive, deletes the copies
// beyond those to keep, and tells how the run ended. The frozen image is
// removed whatever happens. The caller sets the slot of the run.
func (b *Service) finish(ctx context.Context, job *backupJob, t backupTask, place backupPlace) backupRun {
	run := backupRun{State: backupSuccessful, Copy: place.stamp.Format(snapshot.Layout) + ".img"}
	err := b.deliver(ctx, job, t, place)
	if err == nil {
		err = pruneCopies(place.dir, t.Keep)
	}
	if removeErr := os.Remove(place.frozen); removeErr != nil {
		slog.Error("frozen image left behind", "image", place.frozen, "err", removeErr)
	}
	run.At = b.Now()
	switch {
	case err == nil:
		slog.Info("backup task done", "task", t.Name, "copy", run.Copy, "lun", place.lun.Name, "dir", place.dir)
		return run
	case errors.Is(err, context.Canceled):
		run.State, run.Error, run.Copy = backupCancelled, "cancelled", ""
	default:
		run.State, run.Error, run.Copy = backupFailed, err.Error(), ""
		b.Notify.Raise(unifi.BackupFailed, fmt.Sprintf("The backup task %s of %s failed: %v", t.Name, place.lun.Name, err))
	}
	slog.Error("backup task failed", "task", t.Name, "lun", place.lun.Name, "err", err)
	return run
}

// deliver writes the image and its description in the folder of the task. The
// image carries its final name only when it is whole.
func (b *Service) deliver(ctx context.Context, job *backupJob, t backupTask, place backupPlace) error {
	gid, err := makeSharedDirs(filepath.Join(b.SharesDir, t.Share, shareDataDir), place.dir)
	if err != nil {
		return err
	}
	image := filepath.Join(place.dir, place.stamp.Format(snapshot.Layout)+".img")
	partial := image + backupPartialExt
	err = b.Copy(ctx, place.frozen, partial, &job.copied)
	if err == nil {
		err = shareFile(partial, gid)
	}
	if err == nil {
		err = writeSidecar(strings.TrimSuffix(image, ".img")+backupSidecarExt, gid, backupSidecar{
			LunName: place.lun.Name, LunID: place.lun.Serial, SizeBytes: place.lun.SizeBytes,
			WriteCache: place.lun.WriteCache, TakenAt: place.stamp, Task: t.Name,
		})
	}
	if err == nil {
		err = os.Rename(partial, image)
	}
	if err != nil {
		if removeErr := os.Remove(partial); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			slog.Error("incomplete copy left behind", "copy", partial, "err", removeErr)
		}
	}
	return err
}

// shareFile gives a file or a directory the group of the shared drive and
// lets that group write it, whatever the mask of the service.
func shareFile(path string, gid int) error {
	if err := os.Chown(path, -1, gid); err != nil {
		return fmt.Errorf("group of %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	mode := os.FileMode(backupFileMode)
	if info.IsDir() {
		mode = backupDirMode
	}
	return os.Chmod(path, mode)
}

// writeSidecar writes the description of a copy.
func writeSidecar(path string, gid int, doc backupSidecar) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	if err := os.WriteFile(path, raw, backupFileMode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return shareFile(path, gid)
}

// pruneCopies deletes the oldest copies of a folder beyond those to keep,
// with their descriptions. Only files named as a copy are counted or deleted.
func pruneCopies(dir string, keep int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("list the copies in %s: %w", dir, err)
	}
	copies := []string{}
	for _, e := range entries {
		if backupCopyPattern.MatchString(e.Name()) {
			copies = append(copies, e.Name())
		}
	}
	sort.Strings(copies)
	for _, old := range copies[:max(0, len(copies)-keep)] {
		image := filepath.Join(dir, old)
		if err := os.Remove(image); err != nil {
			return fmt.Errorf("delete the copy %s: %w", image, err)
		}
		sidecar := strings.TrimSuffix(image, ".img") + backupSidecarExt
		if err := os.Remove(sidecar); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete %s: %w", sidecar, err)
		}
		slog.Info("copy deleted by the retention", "image", image, "kept", keep)
	}
	return nil
}

// SparseCopy writes dst as a copy of src that keeps its holes: only the data
// is read and written, and dst gets the size of src. It stops when ctx is
// cancelled. copied counts the bytes written so far. dst must not exist.
func SparseCopy(ctx context.Context, src, dst string, copied *atomic.Int64) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("size of %s: %w", src, err)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, backupFileMode)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	defer out.Close()
	for offset := int64(0); offset < info.Size(); {
		start, end, err := nextData(in, offset, info.Size())
		if err != nil {
			return fmt.Errorf("read %s: %w", src, err)
		}
		if err := (sparseFiles{in: in, out: out, copied: copied}).copyRange(ctx, start, end); err != nil {
			return fmt.Errorf("copy %s to %s: %w", src, dst, err)
		}
		offset = end
	}
	if err := out.Truncate(info.Size()); err != nil {
		return fmt.Errorf("size %s: %w", dst, err)
	}
	return out.Sync()
}

// nextData returns the next range of data of a file at or after offset. A
// file that ends with a hole returns an empty range at its end.
func nextData(in *os.File, offset, size int64) (int64, int64, error) {
	start, err := in.Seek(offset, unix.SEEK_DATA)
	if errors.Is(err, unix.ENXIO) {
		return size, size, nil
	}
	if err != nil {
		return 0, 0, err
	}
	end, err := in.Seek(start, unix.SEEK_HOLE)
	return start, end, err
}

// sparseFiles is a copy in progress: the two open files, and the count of
// the bytes written so far.
type sparseFiles struct {
	in, out *os.File
	copied  *atomic.Int64
}

// copyRange copies one range of data, a chunk at a time.
func (f sparseFiles) copyRange(ctx context.Context, start, end int64) error {
	in, out, copied := f.in, f.out, f.copied
	for start < end {
		if err := ctx.Err(); err != nil {
			return err
		}
		length := min(end-start, copyChunk)
		written, err := io.Copy(io.NewOffsetWriter(out, start), io.NewSectionReader(in, start, length))
		copied.Add(written)
		if err != nil {
			return err
		}
		start += length
	}
	return nil
}
