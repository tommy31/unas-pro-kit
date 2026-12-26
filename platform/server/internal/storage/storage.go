// Package storage is what unas-kitd asks of the btrfs volume of the NAS:
// image files, copies that share their data, free space, the extents a file
// holds, and files replaced in one step.
package storage

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// noCOW is FS_NOCOW_FL, the attribute of a file that btrfs writes in place.
const noCOW = 0x00800000

// CreateImage creates a new image file: sparse for thin, fully allocated for thick.
func CreateImage(path string, size int64, thick bool) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return web.Conflict("an image named %s already exists", filepath.Base(path))
	}
	if err != nil {
		return fmt.Errorf("create image: %w", err)
	}
	defer f.Close()
	if thick {
		err = unix.Fallocate(int(f.Fd()), 0, 0, size)
	} else {
		err = f.Truncate(size)
	}
	if err != nil {
		if removeErr := os.Remove(path); removeErr != nil {
			slog.Error("image left behind", "image", path, "err", removeErr)
		}
		return fmt.Errorf("size image %s: %w", path, err)
	}
	return nil
}

// FreeBytes returns the space an unprivileged write can still use in dir.
func FreeBytes(dir string) (int64, error) {
	_, free, err := VolumeSpace(dir)
	return int64(free), err
}

// CheckLUNDir verifies that dir is a mounted volume whose new files skip
// copy-on-write: an image written elsewhere would fill the system disk, and
// copy-on-write fragments a LUN on btrfs.
func CheckLUNDir(dir string) error {
	var here, parent unix.Stat_t
	if err := unix.Stat(dir, &here); err != nil {
		return fmt.Errorf("LUN directory %s: %w", dir, err)
	}
	if err := unix.Stat(filepath.Dir(dir), &parent); err != nil {
		return fmt.Errorf("LUN directory %s: %w", dir, err)
	}
	if here.Dev == parent.Dev {
		return fmt.Errorf("LUN directory %s is not mounted", dir)
	}
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("LUN directory %s: %w", dir, err)
	}
	defer f.Close()
	flags, err := unix.IoctlGetInt(int(f.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		return fmt.Errorf("attributes of %s: %w", dir, err)
	}
	if flags&noCOW == 0 {
		return fmt.Errorf("LUN directory %s lacks the no-copy-on-write attribute", dir)
	}
	return nil
}

// ReflinkCopy creates dst as a copy of src that shares its data on disk: it
// takes no space and no time, whatever the size. Both files must be on the
// same btrfs volume. The pending writes of src are on disk before it returns.
func ReflinkCopy(src, dst string) error {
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
	if cloneErr := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); cloneErr != nil {
		err = fmt.Errorf("clone %s to %s: %w", src, dst, cloneErr)
	} else {
		err = out.Sync()
	}
	if err != nil {
		if removeErr := os.Remove(dst); removeErr != nil {
			slog.Error("incomplete copy left behind", "copy", dst, "err", removeErr)
		}
	}
	return err
}

// ReflinkOver gives the existing file dst the data of src, which it then
// shares on disk. Both files must be on the same btrfs volume. Either dst
// holds all the data of src, or it is left as it was.
func ReflinkOver(src, dst string) error {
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
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		return fmt.Errorf("clone %s over %s: %w", src, dst, err)
	}
	return out.Sync()
}

// VolumeSpace returns the size and the free space of the volume that holds dir.
func VolumeSpace(dir string) (total, free uint64, err error) {
	var volume unix.Statfs_t
	if err := unix.Statfs(dir, &volume); err != nil {
		return 0, 0, fmt.Errorf("space of %s: %w", dir, err)
	}
	return volume.Blocks * uint64(volume.Bsize), volume.Bavail * uint64(volume.Bsize), nil
}

// TotalBytes returns the size of the volume that holds dir.
func TotalBytes(dir string) (int64, error) {
	total, _, err := VolumeSpace(dir)
	return int64(total), err
}

// ReplaceFile gives path the content data in one step, readable by the
// service only: a crash or a power cut leaves the old file or the new one,
// never half of one, and never an empty one.
func ReplaceFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	draft, err := os.CreateTemp(dir, filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = draft.Write(data)
	if err == nil {
		err = draft.Chmod(0o600)
	}
	if err == nil {
		err = draft.Sync()
	}
	if closed := draft.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(draft.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(draft.Name()))
	}
	return syncDir(dir)
}

// syncDir puts on disk the names a directory holds, so that a renamed file
// is still there after a power cut.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Btrfs is the volume of the NAS as the service uses it: where the LUN
// images are, their copies that share data, and the space that is left.
type Btrfs struct{}

// Check verifies that dir is a mounted volume whose new files skip copy-on-write.
func (Btrfs) Check(dir string) error { return CheckLUNDir(dir) }

// Clone creates dst as a copy of src that shares its data on disk.
func (Btrfs) Clone(src, dst string) error { return ReflinkCopy(src, dst) }

// CloneOver gives the existing file dst the data of src, which it then shares on disk.
func (Btrfs) CloneOver(src, dst string) error { return ReflinkOver(src, dst) }

// FreeBytes returns the space an unprivileged write can still use in dir.
func (Btrfs) FreeBytes(dir string) (int64, error) { return FreeBytes(dir) }

// TotalBytes returns the size of the volume that holds dir.
func (Btrfs) TotalBytes(dir string) (int64, error) { return TotalBytes(dir) }
