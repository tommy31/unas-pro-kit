package throughput_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/throughput"
)

// TestHistoryIsKeptAcrossARestart checks that the points of a history that
// is saved are the points of the history that is loaded.
func TestHistoryIsKeptAcrossARestart(t *testing.T) {
	h := throughput.NewHistory()
	at := testkit.FixedNow()
	for step := 0; step < 50; step++ {
		at = at.Add(30 * time.Second)
		h.Add(at, 1000, 500)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "throughput.json")
	if err := throughput.Save(path, h.Stored()); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("history file: got %v, %v, want mode 0600", info, err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("got %d files next to the history, want the history alone", len(left))
	}
	kept, err := throughput.Load(path, at)
	if err != nil || len(kept) != len(throughput.Ranges) {
		t.Fatalf("got %v, %v, want one series by range", kept, err)
	}
	points := kept["1d"].Recent(at)
	if len(points) == 0 {
		t.Fatal("the range of one day: got no point after 25 minutes")
	}
	for _, p := range points {
		if p.ReadBytesPerSecond != 1000 || p.WriteBytesPerSecond != 500 {
			t.Errorf("got %+v, want 1000 and 500 bytes per second", p)
		}
	}
}

// TestLoadRefuses checks the files a history is not taken from.
func TestLoadRefuses(t *testing.T) {
	point := func(at string) string { return `{"at":"` + at + `","readBytesPerSecond":1,"writeBytesPerSecond":1}` }
	many := strings.TrimSuffix(strings.Repeat(point("2026-12-24T11:00:00Z")+",", 169), ",")
	cases := map[string]string{
		"not JSON":       `{`,
		"another format": `{"version":2,"series":{}}`,
		"unknown field":  `{"version":1,"series":{},"extra":1}`,
		"unknown range":  `{"version":1,"series":{"1m":[]}}`,
		"too many":       `{"version":1,"series":{"1w":[` + many + `]}}`,
		"not a time":     `{"version":1,"series":{"1h":[` + point("noon") + `]}}`,
		"in the future":  `{"version":1,"series":{"1h":[` + point("2026-12-24T12:00:30Z") + `]}}`,
		"off the grid":   `{"version":1,"series":{"1d":[` + point("2026-12-24T11:05:00Z") + `]}}`,
		"out of order":   `{"version":1,"series":{"1h":[` + point("2026-12-24T11:00:30Z") + "," + point("2026-12-24T11:00:00Z") + `]}}`,
		"negative":       `{"version":1,"series":{"1h":[{"at":"2026-12-24T11:00:00Z","readBytesPerSecond":-1,"writeBytesPerSecond":0}]}}`,
	}
	path := filepath.Join(t.TempDir(), "throughput.json")
	for name, content := range cases {
		testkit.Put(t, path, content)
		if kept, err := throughput.Load(path, testkit.FixedNow()); err == nil {
			t.Errorf("%s: got %v, want a refusal", name, kept)
		}
	}
	if _, err := throughput.Load(filepath.Dir(path), testkit.FixedNow()); err == nil {
		t.Error("a directory in place of the file: want an error")
	}
	if _, err := throughput.RangeNamed("1m"); err == nil {
		t.Error("a range that does not exist: want an error")
	}
}

// TestSaveLeavesNoDraft checks that a history that cannot be written leaves nothing behind.
func TestSaveLeavesNoDraft(t *testing.T) {
	dir := t.TempDir()
	taken := filepath.Join(dir, "taken")
	testkit.Put(t, filepath.Join(taken, "kept"), "")
	if err := throughput.Save(taken, throughput.NewHistory().Stored()); err == nil {
		t.Error("a directory in place of the file: want an error")
	}
	if err := throughput.Save(filepath.Join(dir, "missing", "throughput.json"), throughput.NewHistory().Stored()); err == nil {
		t.Error("no directory: want an error")
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("got %d entries, want the directory alone and no draft", len(left))
	}
}
