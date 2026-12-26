package storage

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// TestCreateImageThick checks that a thick image has all its blocks allocated.
func TestCreateImageThick(t *testing.T) {
	file := filepath.Join(t.TempDir(), "thick.img")
	if err := CreateImage(file, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if used := info.Sys().(*syscall.Stat_t).Blocks * 512; info.Size() != 1<<20 || used < 1<<20 {
		t.Errorf("size %d, allocated %d, want both at least 1 MiB", info.Size(), used)
	}
	if err := CreateImage(filepath.Join(file, "x.img"), 1, false); err == nil {
		t.Error("image created under a file")
	}
}

// TestCheckLUNDirRefusesUnusableDirectories checks the directories no image may be written to.
func TestCheckLUNDirRefusesUnusableDirectories(t *testing.T) {
	for _, dir := range []string{t.TempDir(), filepath.Join(t.TempDir(), "missing"), "/proc"} {
		if err := CheckLUNDir(dir); err == nil {
			t.Errorf("checkLUNDir(%s) accepted it", dir)
		}
	}
	if _, err := FreeBytes(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("free space of a missing directory was read")
	}
}

// TestReflinkCopy checks the copy where the volume allows it, and that a copy
// the volume refuses leaves no file: the real sharing is checked on the NAS.
func TestReflinkCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.img"), filepath.Join(dir, "dst.img")
	testkit.Put(t, src, "content")
	if err := ReflinkCopy(filepath.Join(dir, "missing.img"), dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing source: got %v, want not exist", err)
	}
	if err := ReflinkCopy(src, src); !errors.Is(err, os.ErrExist) {
		t.Errorf("existing destination: got %v, want exist", err)
	}
	if got := testkit.ReadStart(t, src, 7); got != "content" {
		t.Errorf("refused copy changed its destination: %q", got)
	}
	err := ReflinkCopy(src, dst)
	_, statErr := os.Stat(dst)
	switch {
	case err == nil && testkit.ReadStart(t, dst, 7) != "content":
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
	testkit.Put(t, src, "content")
	if err := ReflinkOver(src, dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing destination: got %v, want not exist", err)
	}
	testkit.Put(t, dst, "present")
	if err := ReflinkOver(filepath.Join(dir, "missing.img"), dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing source: got %v, want not exist", err)
	}
	want := "content"
	if err := ReflinkOver(src, dst); err != nil {
		want = "present"
	}
	if got := testkit.ReadStart(t, dst, 7); got != want {
		t.Errorf("destination holds %q, want %q", got, want)
	}
}

// TestReplaceFile checks that a file is replaced whole, readable by the
// service only, and that a failure leaves neither a draft nor a change.
func TestReplaceFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tasks.json")
	for _, content := range []string{"first", "second"} {
		if err := ReplaceFile(path, []byte(content)); err != nil {
			t.Fatalf("replaceFile: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != content {
			t.Fatalf("got %q, %v, want %q", got, err, content)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v, want 0600", info.Mode(), err)
	}
	if err := ReplaceFile(filepath.Join(dir, "missing", "tasks.json"), []byte("x")); err == nil {
		t.Error("a file was written in a directory that does not exist")
	}
	// A directory in the place of the file cannot be replaced by a file.
	taken := filepath.Join(dir, "taken")
	if err := os.MkdirAll(filepath.Join(taken, "inside"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceFile(taken, []byte("x")); err == nil {
		t.Error("a directory that holds a file was replaced")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Errorf("the directory holds %d entries, %v, want the file and the directory, and no draft", len(entries), err)
	}
}

// TestVolumeSpace checks the three readings of the space of a volume.
func TestVolumeSpace(t *testing.T) {
	dir := t.TempDir()
	total, free, err := VolumeSpace(dir)
	if err != nil || total == 0 || free > total {
		t.Fatalf("volumeSpace: %d total, %d free, %v", total, free, err)
	}
	if got, err := TotalBytes(dir); err != nil || got != int64(total) {
		t.Errorf("totalBytes: %d, %v, want %d", got, err, total)
	}
	if _, err := TotalBytes(filepath.Join(dir, "missing")); err == nil {
		t.Error("the size of the volume of a missing directory was read")
	}
}

// TestBtrfsAnswersAsTheFunctionsOfThePackage checks that the volume given to
// the service reads the same space, and refuses the same directory, as the
// functions it stands for.
func TestBtrfsAnswersAsTheFunctionsOfThePackage(t *testing.T) {
	dir := t.TempDir()
	vol := Btrfs{}
	if total, err := vol.TotalBytes(dir); err != nil || total <= 0 {
		t.Errorf("TotalBytes = %d, %v, want the size of the volume", total, err)
	}
	if free, err := vol.FreeBytes(dir); err != nil || free <= 0 {
		t.Errorf("FreeBytes = %d, %v, want the space left", free, err)
	}
	if got, want := vol.Check(dir) == nil, CheckLUNDir(dir) == nil; got != want {
		t.Errorf("Check accepts the directory: %v, CheckLUNDir: %v", got, want)
	}
	missing := filepath.Join(dir, "missing.img")
	if err := vol.Clone(missing, filepath.Join(dir, "copy.img")); err == nil {
		t.Error("Clone of a missing image must fail")
	}
	if err := vol.CloneOver(missing, filepath.Join(dir, "other.img")); err == nil {
		t.Error("CloneOver of a missing image must fail")
	}
}
