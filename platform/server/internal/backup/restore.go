package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	restoreRunning = "running"
	lunImageMode   = 0o600
)

// backupCopyJSON is one copy of a LUN found in a folder of a shared drive.
type backupCopyJSON struct {
	Lun       string    `json:"lun"`
	Copy      string    `json:"copy"`
	TakenAt   time.Time `json:"takenAt"`
	SizeBytes int64     `json:"sizeBytes"`
	UsedBytes int64     `json:"usedBytes"`
}

// copyRestoreRequest is the body of POST /ext/backup-copies/restore: the copy
// to read, and the LUN to make of it.
type copyRestoreRequest struct {
	Share        string   `json:"share"`
	Folder       string   `json:"folder"`
	Lun          string   `json:"lun"`
	Copy         string   `json:"copy"`
	Name         string   `json:"name"`
	HostGroupIDs []string `json:"hostGroupIds"`
}

// restoreJSON is the restore in progress, or how the last one ended.
type restoreJSON struct {
	Name        string     `json:"name"`
	Copy        string     `json:"copy"`
	State       string     `json:"state"`
	Error       string     `json:"error"`
	StartedAt   time.Time  `json:"startedAt"`
	At          *time.Time `json:"at,omitempty"`
	CopiedBytes int64      `json:"copiedBytes"`
	TotalBytes  int64      `json:"totalBytes"`
}

// restoreRun is a restore and the job that carries it while it copies.
type restoreRun struct {
	doc restoreJSON
	job *backupJob
}

// restoreState describes the restore in progress or the last one, if any.
func (b *Service) restoreState() *restoreJSON {
	if b.restore == nil {
		return nil
	}
	doc := b.restore.doc
	if doc.State == restoreRunning {
		doc.CopiedBytes = b.restore.job.copied.Load()
	}
	return &doc
}

// copiesIn lists the copies of one LUN in its directory, oldest first.
func copiesIn(data, dir, lun string) ([]backupCopyJSON, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list the copies in %s: %w", dir, err)
	}
	list := []backupCopyJSON{}
	for _, e := range entries {
		if !backupCopyPattern.MatchString(e.Name()) {
			continue
		}
		info, err := regularFile(data, filepath.Join(dir, e.Name()))
		if err != nil {
			continue // a link named as a copy is not one
		}
		taken, err := time.Parse(snapshot.Layout, strings.TrimSuffix(e.Name(), ".img"))
		stat, ok := info.Sys().(*syscall.Stat_t)
		if err != nil || !ok {
			continue
		}
		list = append(list, backupCopyJSON{Lun: lun, Copy: e.Name(), TakenAt: taken, SizeBytes: info.Size(), UsedBytes: int64(stat.Blocks) * 512})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Copy < list[j].Copy })
	return list, nil
}

// listCopies answers GET /ext/backup-copies?share=&folder=: the copies of
// every LUN found in a folder of a shared drive, whether a task still names
// that folder or not.
func (b *Service) listCopies(w http.ResponseWriter, req *http.Request) {
	b.LIO.Lock()
	defer b.LIO.Unlock()
	query := req.URL.Query()
	folder, err := b.folder(query.Get("share"), query.Get("folder"))
	if err != nil {
		web.RespondError(w, req, err)
		return
	}
	data := filepath.Join(b.SharesDir, query.Get("share"), shareDataDir)
	list := []backupCopyJSON{}
	entries, err := os.ReadDir(folder)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		web.InternalError(w, "list the folder of the copies", err)
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !lun.NamePattern.MatchString(e.Name()) {
			continue
		}
		copies, err := copiesIn(data, filepath.Join(folder, e.Name()), e.Name())
		if err != nil {
			web.InternalError(w, "list the copies", err)
			return
		}
		list = append(list, copies...)
	}
	web.WriteJSON(w, http.StatusOK, map[string][]backupCopyJSON{"copies": list})
}

// copySource is a copy to restore: its image, what describes it, and the
// space its data takes.
type copySource struct {
	image     string
	side      backupSidecar
	usedBytes int64
}

// copySource returns the image of a copy and what describes it. A copy
// without its description is restored with the write cache off.
func (b *Service) copySource(in copyRestoreRequest) (copySource, error) {
	folder, err := b.folder(in.Share, in.Folder)
	if err != nil {
		return copySource{}, err
	}
	if !lun.NamePattern.MatchString(in.Lun) || !backupCopyPattern.MatchString(in.Copy) {
		return copySource{}, web.BadRequest("lun and copy must name a copy as the list gives it")
	}
	data := filepath.Join(b.SharesDir, in.Share, shareDataDir)
	image := filepath.Join(folder, in.Lun, in.Copy)
	info, err := regularFile(data, image)
	if errors.Is(err, os.ErrNotExist) {
		return copySource{}, web.NotFound("copy")
	}
	if err != nil {
		return copySource{}, web.Conflict("this copy cannot be read: %v", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return copySource{}, fmt.Errorf("copy %s: no block count", image)
	}
	side := backupSidecar{SizeBytes: info.Size()}
	path := strings.TrimSuffix(image, ".img") + backupSidecarExt
	if _, err := regularFile(data, path); err == nil {
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, &side)
		}
		if err != nil || side.SizeBytes != info.Size() {
			return copySource{}, web.Conflict("the description of this copy does not match its image: %s", path)
		}
	}
	return copySource{image: image, side: side, usedBytes: int64(stat.Blocks) * 512}, nil
}

// deleteCopy answers POST /ext/backup-copies/delete: one copy is deleted from
// its shared drive, with what describes it. It is refused while a backup or a
// restore runs: one of them may be reading the copy or its folder.
func (b *Service) deleteCopy(_ context.Context, _ string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[copyRestoreRequest](body)
	if err != nil {
		return nil, err
	}
	folder, err := b.folder(in.Share, in.Folder)
	if err != nil {
		return nil, err
	}
	if !lun.NamePattern.MatchString(in.Lun) || !backupCopyPattern.MatchString(in.Copy) {
		return nil, web.BadRequest("lun and copy must name a copy as the list gives it")
	}
	if b.job != nil {
		return nil, web.Conflict("a backup or a restore runs: delete the copy when it is over")
	}
	data := filepath.Join(b.SharesDir, in.Share, shareDataDir)
	image := filepath.Join(folder, in.Lun, in.Copy)
	if _, err := regularFile(data, image); errors.Is(err, os.ErrNotExist) {
		return nil, web.NotFound("copy")
	} else if err != nil {
		return nil, web.Conflict("this copy is not deleted: %v", err)
	}
	if err := os.Remove(image); err != nil {
		return nil, fmt.Errorf("delete the copy %s: %w", image, err)
	}
	// What describes the copy goes with it, unless a link took its name.
	sidecar := strings.TrimSuffix(image, ".img") + backupSidecarExt
	if _, err := regularFile(data, sidecar); err == nil {
		if err := os.Remove(sidecar); err != nil {
			return nil, fmt.Errorf("delete %s: %w", sidecar, err)
		}
	}
	slog.Info("copy deleted on request", "image", image)
	return map[string]string{"deleted": in.Copy}, nil
}

// restoreCopy answers POST /ext/backup-copies/restore: a new LUN is made of a
// copy. The image is copied in the background and the answer does not wait
// for it: the list of the tasks tells the progress and the result.
func (b *Service) restoreCopy(_ context.Context, _ string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[copyRestoreRequest](body)
	if err != nil {
		return nil, err
	}
	if !lun.NamePattern.MatchString(in.Name) {
		return nil, web.BadRequest("name: 1 to 63 letters, digits, '_', '.' or '-', starting with a letter or digit")
	}
	if b.job != nil {
		return nil, web.Conflict("a backup or a restore is running: wait for it or cancel it")
	}
	source, err := b.copySource(in)
	if err != nil {
		return nil, err
	}
	image, side := source.image, source.side
	if _, err := b.Snapshots.NewLUNTargets(snapshot.RestoreRequest{Name: in.Name, HostGroupIDs: in.HostGroupIDs}); err != nil {
		return nil, err
	}
	file := filepath.Join(b.Dir, in.Name+".img")
	if _, err := os.Lstat(file); err == nil {
		return nil, web.Conflict("an image named %s already exists", filepath.Base(file))
	}
	if err := b.Snapshots.CheckRoom(in.Name, source.usedBytes); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(b.Work, backupCopyDeadline)
	job := &backupJob{started: b.Now(), total: source.usedBytes, cancel: cancel}
	b.job = job
	b.restore = &restoreRun{job: job, doc: restoreJSON{
		Name: in.Name, Copy: in.Lun + "/" + in.Copy, State: restoreRunning, StartedAt: job.started, TotalBytes: source.usedBytes,
	}}
	b.jobs.Add(1)
	go func() {
		defer b.jobs.Done()
		defer cancel()
		err := b.Copy(ctx, image, file, &job.copied)
		if err == nil {
			err = os.Chmod(file, lunImageMode)
		}
		b.conclude(ctx, restoredImage{in: in, file: file, side: side}, err)
	}()
	return b.restoreState(), nil
}

// restoredImage is a copy written back next to the LUNs: what was asked,
// the image file, and the description that came with the copy.
type restoredImage struct {
	in   copyRestoreRequest
	file string
	side backupSidecar
}

// conclude ends a restore: the copied image becomes a LUN, or is removed when
// the copy or LIO failed. The result is kept for the page.
func (b *Service) conclude(ctx context.Context, image restoredImage, err error) {
	in, file := image.in, image.file
	b.LIO.Lock()
	defer b.LIO.Unlock()
	job := b.job
	b.job = nil
	if err == nil {
		err = b.attach(ctx, in, file, image.side)
	}
	now := b.Now()
	doc := &b.restore.doc
	doc.At, doc.CopiedBytes, doc.State = &now, job.copied.Load(), backupSuccessful
	if err == nil {
		slog.Info("copy restored as a LUN", "copy", doc.Copy, "lun", in.Name)
		return
	}
	b.LUNs.DiscardImage(file)
	doc.State, doc.Error = backupFailed, err.Error()
	if errors.Is(err, context.Canceled) {
		doc.State, doc.Error = backupCancelled, "cancelled"
	}
	slog.Error("restore of a copy failed", "copy", doc.Copy, "lun", in.Name, "err", err)
}

// attach creates the LUN on the restored image. The name and the host groups
// are checked again: they may have changed while the image was copied.
func (b *Service) attach(ctx context.Context, in copyRestoreRequest, file string, side backupSidecar) error {
	iqns, err := b.Snapshots.NewLUNTargets(snapshot.RestoreRequest{Name: in.Name, HostGroupIDs: in.HostGroupIDs})
	if err != nil {
		return err
	}
	params := map[string]any{"name": in.Name, "file": file, "size": side.SizeBytes, "write_back": side.WriteCache, "targets": iqns}
	return b.LIO.Apply(ctx, "create_lun", params)
}

// cancelRestore answers POST /ext/backup-copies/restore/cancel: the restore
// in progress stops and leaves no image.
func (b *Service) cancelRestore(_ context.Context, _ string, _ json.RawMessage) (any, error) {
	if b.job == nil || b.restore == nil || b.restore.job != b.job {
		return nil, web.Conflict("no restore is running")
	}
	b.job.cancel()
	return b.restoreState(), nil
}
