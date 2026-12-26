package testkit

import (
	"io"
	"os"
)

// CopyStart stands in for the reflink copy, which needs btrfs: it copies the
// first block of src, where the tests write, and gives dst the size of src.
func CopyStart(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.CopyN(out, in, 4096); err != nil {
		return err
	}
	if err := out.Truncate(info.Size()); err != nil {
		return err
	}
	return out.Sync()
}

// CopyOver stands in for the reflink over an existing image, which needs
// btrfs: it copies the first block of src into dst, which must exist.
func CopyOver(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.CopyN(out, in, 4096); err != nil {
		return err
	}
	return out.Sync()
}
