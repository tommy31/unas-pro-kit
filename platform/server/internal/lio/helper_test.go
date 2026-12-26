package lio_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
)

// TestHelperApply checks what the script receives and how its failure is reported.
func TestHelperApply(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "lio_apply.py")
	ok := filepath.Join(dir, "ok")
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(ok, []byte("#!/bin/sh\ncat > \"$4.in\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("#!/bin/sh\necho 'SyntaxWarning: noise' >&2\necho 'RTSLibError: boom' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (lio.Helper{Python: ok, Script: script}).Apply(context.Background(), "delete_lun", map[string]any{"name": "vm1"}); err != nil {
		t.Fatal(err)
	}
	sent, err := os.ReadFile(script + ".in")
	if err != nil || string(sent) != `{"op":"delete_lun","params":{"name":"vm1"}}` {
		t.Errorf("script received %q (%v)", sent, err)
	}
	err = lio.Helper{Python: bad, Script: script}.Apply(context.Background(), "delete_lun", nil)
	if err == nil || !strings.HasSuffix(err.Error(), "RTSLibError: boom") {
		t.Errorf("got %v, want the last line of the script", err)
	}
	if err := (lio.Helper{Python: ok, Script: script}).Apply(context.Background(), "x", map[string]any{"bad": make(chan int)}); err == nil {
		t.Error("unencodable change was sent")
	}
}
