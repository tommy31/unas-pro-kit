package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestCreateImageThick checks that a thick image has all its blocks allocated.
func TestCreateImageThick(t *testing.T) {
	file := filepath.Join(t.TempDir(), "thick.img")
	if err := createImage(file, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if used := info.Sys().(*syscall.Stat_t).Blocks * 512; info.Size() != 1<<20 || used < 1<<20 {
		t.Errorf("size %d, allocated %d, want both at least 1 MiB", info.Size(), used)
	}
	if err := createImage(filepath.Join(file, "x.img"), 1, false); err == nil {
		t.Error("image created under a file")
	}
}

// TestCheckLUNDirRefusesUnusableDirectories checks the directories no image may be written to.
func TestCheckLUNDirRefusesUnusableDirectories(t *testing.T) {
	for _, dir := range []string{t.TempDir(), filepath.Join(t.TempDir(), "missing"), "/proc"} {
		if err := checkLUNDir(dir); err == nil {
			t.Errorf("checkLUNDir(%s) accepted it", dir)
		}
	}
	if _, err := freeBytes(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("free space of a missing directory was read")
	}
}

// TestReflinkCopy checks the copy where the volume allows it, and that a copy
// the volume refuses leaves no file: the real sharing is checked on the NAS.
func TestReflinkCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.img"), filepath.Join(dir, "dst.img")
	put(t, src, "content")
	if err := reflinkCopy(filepath.Join(dir, "missing.img"), dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing source: got %v, want not exist", err)
	}
	if err := reflinkCopy(src, src); !errors.Is(err, os.ErrExist) {
		t.Errorf("existing destination: got %v, want exist", err)
	}
	if got := readStart(t, src, 7); got != "content" {
		t.Errorf("refused copy changed its destination: %q", got)
	}
	err := reflinkCopy(src, dst)
	_, statErr := os.Stat(dst)
	switch {
	case err == nil && readStart(t, dst, 7) != "content":
		t.Error("copy differs from its source")
	case err != nil && !errors.Is(statErr, os.ErrNotExist):
		t.Errorf("failed copy (%v) left a file behind: %v", err, statErr)
	}
}

// TestReflinkOver checks that only an existing image is written over, and
// that a refused write leaves it as it was: the real sharing is checked on
// the NAS.
func TestReflinkOver(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.img"), filepath.Join(dir, "dst.img")
	put(t, src, "content")
	if err := reflinkOver(src, dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing destination: got %v, want not exist", err)
	}
	put(t, dst, "present")
	if err := reflinkOver(filepath.Join(dir, "missing.img"), dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing source: got %v, want not exist", err)
	}
	want := "content"
	if err := reflinkOver(src, dst); err != nil {
		want = "present"
	}
	if got := readStart(t, dst, 7); got != want {
		t.Errorf("destination holds %q, want %q", got, want)
	}
}
