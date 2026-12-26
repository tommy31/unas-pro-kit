package testkit

import "syscall"

// Volume stands for the volume of the LUN images: it accepts every
// directory, copies files whole and reads the real space, unless a test
// replaces one of its calls.
type Volume struct {
	CheckDir             func(dir string) error
	CloneFile, Overwrite func(src, dst string) error
	Free, Total          func(dir string) (int64, error)
}

// NewVolume returns a volume that behaves well.
func NewVolume() *Volume {
	return &Volume{CheckDir: func(string) error { return nil }, CloneFile: CopyStart, Overwrite: CopyOver, Free: freeBytes, Total: totalBytes}
}

func (v *Volume) Check(dir string) error               { return v.CheckDir(dir) }
func (v *Volume) Clone(src, dst string) error          { return v.CloneFile(src, dst) }
func (v *Volume) CloneOver(src, dst string) error      { return v.Overwrite(src, dst) }
func (v *Volume) FreeBytes(dir string) (int64, error)  { return v.Free(dir) }
func (v *Volume) TotalBytes(dir string) (int64, error) { return v.Total(dir) }

// freeBytes returns the space an unprivileged write can still use in dir.
func freeBytes(dir string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}

// totalBytes returns the size of the volume that holds dir.
func totalBytes(dir string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Blocks) * int64(stat.Bsize), nil
}
