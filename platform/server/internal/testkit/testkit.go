// Package testkit holds what the tests of several packages of unas-kitd
// share: a fake LIO tree, the capture of the journal, and fixed values.
package testkit

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
)

const (
	User      = "owner-id-123"
	Pool      = "11111111-2222-3333-4444-555555555555"
	Target    = "iqn.2026-12.lan.unas:vm"
	Host      = "iqn.2026-12.lan.example:node"
	Serial    = "c4430898-235d-4b30-94de-e84bceb2f7ef"
	ImageSize = 1 << 20
)

// FixedNow returns a constant time so that what depends on the clock is predictable.
func FixedNow() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) }

// Journal collects what the service logs during a test: the lines systemd keeps on the NAS.
type Journal struct {
	mu   sync.Mutex
	text bytes.Buffer
}

// Write adds what the logger sends.
func (j *Journal) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.text.Write(p)
}

// String returns everything logged so far.
func (j *Journal) String() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.text.String()
}

// Applied counts the changes the service says it applied.
func (j *Journal) Applied() int { return strings.Count(j.String(), "level=INFO msg=applied ") }

// CaptureJournal sends the log of the service to a journal until the test
// ends, as lines without a time: level, message, then the attributes.
func CaptureJournal(t *testing.T) *Journal {
	t.Helper()
	j, before := &Journal{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(j, &slog.HandlerOptions{ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
		if attr.Key == slog.TimeKey && len(groups) == 0 {
			return slog.Attr{}
		}
		return attr
	}})))
	t.Cleanup(func() { slog.SetDefault(before) })
	return j
}

// Put writes one fake configfs attribute, creating its parent directories.
func Put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// FakeLIO builds a configfs tree with one sparse LUN "vm1" exported by one
// target to one host without a session, and returns the root of the tree.
func FakeLIO(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	image := filepath.Join(t.TempDir(), "vm1.img")
	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(image, ImageSize); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(root, "core", "fileio_0", "vm1")
	Put(t, filepath.Join(root, "core", "fileio_0", "hba_info"), "HBA Index: 1")
	Put(t, filepath.Join(store, "udev_path"), image)
	Put(t, filepath.Join(store, "wwn", "vpd_unit_serial"), lio.SerialPrefix+Serial)
	Put(t, filepath.Join(store, "attrib", "emulate_write_cache"), "0")

	tpg := filepath.Join(root, "iscsi", Target, lio.PortalGroup)
	Put(t, filepath.Join(root, "iscsi", "discovery_auth", "enforce_discovery_auth"), "0")
	Put(t, filepath.Join(tpg, "enable"), "1")
	Put(t, filepath.Join(tpg, "param", "TargetAlias"), "VM hosts")
	Put(t, filepath.Join(tpg, "attrib", "authentication"), "0")
	Put(t, filepath.Join(tpg, "auth", "userid"), lio.UnsetAuth)
	Put(t, filepath.Join(tpg, "lun", "lun_0", "alua_tg_pt_gp"), "")
	Put(t, filepath.Join(tpg, "acls", Host, "tag"), "linux")
	Put(t, filepath.Join(tpg, "acls", Host, "info"), lio.NoSessionPrefix+" for Initiator Endpoint: "+Host)
	if err := os.MkdirAll(filepath.Join(tpg, "np", "0.0.0.0:3260"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tpg, "lun", "lun_0", "ed8fd30b69")
	if err := os.Symlink("../../../../../../target/core/fileio_0/vm1", link); err != nil {
		t.Fatal(err)
	}
	return root
}

// WriteStart writes text at the start of an image and keeps its size.
func WriteStart(t *testing.T, file, text string) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte(text), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

// ReadStart returns the first bytes of an image.
func ReadStart(t *testing.T, file string, length int) string {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	start := make([]byte, length)
	if _, err := io.ReadFull(f, start); err != nil {
		t.Fatal(err)
	}
	return string(start)
}

// ErrCode extracts err.code from a body in the Drive error envelope.
func ErrCode(t *testing.T, body string) string {
	t.Helper()
	var payload struct {
		Err struct{ Msg, Code string } `json:"err"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("body is not the error envelope: %v: %s", err, body)
	}
	return payload.Err.Code
}
