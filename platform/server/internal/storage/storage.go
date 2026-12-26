// Package storage is what unas-kitd asks of the btrfs volume of the NAS:
// image files, copies that share their data, free space, the extents a file
// holds, and files replaced in one step.
package storage

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"unas-kitd/internal/web"
	"unsafe"
)

const (
	fsIocGetFlags = 0x80086601 // FS_IOC_GETFLAGS on 64-bit Linux
	fsNoCOW       = 0x00800000 // FS_NOCOW_FL
)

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
		err = syscall.Fallocate(int(f.Fd()), 0, 0, size)
	} else {
		err = f.Truncate(size)
	}
	if err != nil {
		if removeErr := os.Remove(path); removeErr != nil {
			log.Printf("ERROR image %s left behind: %v", path, removeErr)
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
	var here, parent syscall.Stat_t
	if err := syscall.Stat(dir, &here); err != nil {
		return fmt.Errorf("LUN directory %s: %w", dir, err)
	}
	if err := syscall.Stat(filepath.Dir(dir), &parent); err != nil {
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
	var flags int64
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), fsIocGetFlags, uintptr(unsafe.Pointer(&flags))); errno != 0 {
		return fmt.Errorf("attributes of %s: %w", dir, errno)
	}
	if flags&fsNoCOW == 0 {
		return fmt.Errorf("LUN directory %s lacks the no-copy-on-write attribute", dir)
	}
	return nil
}

const ficlone = 0x40049409 // FICLONE on Linux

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
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ficlone, in.Fd()); errno != 0 {
		return fmt.Errorf("clone %s over %s: %w", src, dst, errno)
	}
	return out.Sync()
}

// VolumeSpace returns the size and the free space of the volume that holds dir.
func VolumeSpace(dir string) (total, free uint64, err error) {
	var volume syscall.Statfs_t
	if err := syscall.Statfs(dir, &volume); err != nil {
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
