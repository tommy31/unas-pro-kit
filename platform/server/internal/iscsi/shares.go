// The shared drives of UniFi Drive as the kit reaches them: which exist, the
// folders in them, and the files and folders the kit may read or make there.
// A link is never followed: it could lead outside the shared drive.
package iscsi

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/s3"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// shareDataDir is the directory of a shared drive that holds its files.
const shareDataDir = ".data"

// shares lists the Drive shared drives: the directories that hold files.
func (b *backups) shares() ([]string, error) {
	entries, err := os.ReadDir(b.sharesDir)
	if err != nil {
		return nil, fmt.Errorf("list the shared drives: %w", err)
	}
	names := []string{}
	for _, e := range entries {
		if !e.IsDir() || !s3.SharePattern.MatchString(e.Name()) {
			continue
		}
		if info, err := os.Stat(filepath.Join(b.sharesDir, e.Name(), shareDataDir)); err == nil && info.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// listShares answers GET /ext/backup-destinations.
func (b *backups) listShares() (any, error) {
	names, err := b.shares()
	if err != nil {
		return nil, err
	}
	return map[string][]string{"shares": names}, nil
}

// listFolders answers GET /ext/backup-folders?share=&folder=: the folders
// directly inside a folder of a shared drive, or inside the drive itself
// when folder is empty, that a task can take as its destination. Only plain
// folders reached through plain folders are listed: a link could lead
// outside the shared drive.
func (b *backups) listFolders(w http.ResponseWriter, req *http.Request) {
	b.wr.lio.Lock()
	defer b.wr.lio.Unlock()
	share, inside := req.URL.Query().Get("share"), req.URL.Query().Get("folder")
	if _, err := b.folder(share, inside); err != nil {
		web.RespondError(w, req, err)
		return
	}
	names, err := plainFolders(filepath.Join(b.sharesDir, share, shareDataDir), filepath.FromSlash(inside))
	if err != nil {
		web.InternalError(w, "list the folders of the shared drive", err)
		return
	}
	web.WriteJSON(w, http.StatusOK, map[string][]string{"folders": names})
}

// plainFolders lists the folders a task can name directly inside a folder
// of a shared drive, given from the root of the drive. A folder that is
// missing, or reached through a link, holds none.
func plainFolders(data, inside string) ([]string, error) {
	names := []string{}
	at := data
	for _, level := range strings.FieldsFunc(inside, func(r rune) bool { return r == filepath.Separator }) {
		at = filepath.Join(at, level)
		info, err := os.Lstat(at)
		if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(at)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() && lun.NamePattern.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// folder returns the directory of a folder of a shared drive, which may not
// exist yet. The shared drive must exist, and the folder is the drive itself
// (no name) or a few plain names: nothing hidden, nothing that climbs.
func (b *backups) folder(share, folder string) (string, error) {
	parts := strings.FieldsFunc(folder, func(r rune) bool { return r == '/' })
	if folder != strings.Join(parts, "/") {
		return "", web.BadRequest("folder: names joined by one '/', with none at either end")
	}
	if len(parts) > maxFolderDepth {
		return "", web.BadRequest("folder: %d levels at most", maxFolderDepth)
	}
	for _, part := range parts {
		if !lun.NamePattern.MatchString(part) {
			return "", web.BadRequest("folder: each level is 1 to 63 letters, digits, '_', '.' or '-', starting with a letter or digit")
		}
	}
	names, err := b.shares()
	if err != nil {
		return "", err
	}
	if !slices.Contains(names, share) {
		return "", web.BadRequest("share: no shared drive named %q", share)
	}
	return filepath.Join(b.sharesDir, share, shareDataDir, filepath.FromSlash(folder)), nil
}

// regularFile returns what a path of a shared drive holds, when it is a
// plain file reached through plain directories. A link is refused: it could
// name a file outside the shared drive.
func regularFile(data, path string) (os.FileInfo, error) {
	rel, err := filepath.Rel(data, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return nil, fmt.Errorf("%s is outside the shared drive", path)
	}
	levels := strings.Split(rel, string(filepath.Separator))
	at := data
	for i, level := range levels {
		at = filepath.Join(at, level)
		info, err := os.Lstat(at)
		if err != nil {
			return nil, err
		}
		last := i == len(levels)-1
		if (last && !info.Mode().IsRegular()) || (!last && !info.IsDir()) {
			return nil, fmt.Errorf("%s is not a plain file in plain folders", path)
		}
		if last {
			return info, nil
		}
	}
	return nil, fmt.Errorf("%s names no file", path)
}

// makeSharedDirs creates dir under the files of a shared drive, level by
// level, and returns the group of the shared drive. A level it creates gets
// that group, so that Drive and its users reach it. A level that is not a
// plain directory is refused: a link could lead outside the shared drive.
func makeSharedDirs(data, dir string) (int, error) {
	var root unix.Stat_t
	if err := unix.Stat(data, &root); err != nil {
		return 0, fmt.Errorf("shared drive %s: %w", data, err)
	}
	gid := int(root.Gid)
	rel, err := filepath.Rel(data, dir)
	if err != nil || strings.HasPrefix(rel, "..") {
		return 0, fmt.Errorf("folder %s is outside the shared drive", dir)
	}
	path := data
	for _, level := range strings.Split(rel, string(filepath.Separator)) {
		path = filepath.Join(path, level)
		err := os.Mkdir(path, backupDirMode)
		if err == nil {
			err = shareFile(path, gid)
		} else if errors.Is(err, os.ErrExist) {
			err = nil
		}
		if err != nil {
			return 0, fmt.Errorf("folder %s: %w", path, err)
		}
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			return 0, fmt.Errorf("folder %s is not a directory", path)
		}
	}
	return gid, nil
}
