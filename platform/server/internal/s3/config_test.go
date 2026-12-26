package s3_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/s3"
)

func TestSetupStates(t *testing.T) {
	good := "S3_SHARE=S3\nS3_PORT=9000\nS3_HOSTS=192.168.1.106,nas.lan\n"
	pair := `"` + testKeyID + "," + testSecret + `"`
	cases := []struct {
		name, settings, auth string
		cert                 bool
		want                 error
		message              string
	}{
		{name: "no share", settings: "S3_SHARE=\nS3_PORT=9000\nS3_HOSTS=\n", want: s3.ErrNotConfigured},
		{name: "no hosts", settings: "S3_SHARE=S3\nS3_PORT=9000\n", want: s3.ErrNotConfigured},
		{name: "bad port", settings: "S3_SHARE=S3\nS3_PORT=90\nS3_HOSTS=nas.lan\n", message: "malformed"},
		{name: "bad share", settings: "S3_SHARE=../x\nS3_PORT=9000\nS3_HOSTS=nas.lan\n", message: "malformed"},
		{name: "bad host", settings: "S3_SHARE=S3\nS3_PORT=9000\nS3_HOSTS=nas.lan,bad host\n", message: "malformed"},
		{name: "no certificate", settings: good, auth: "RCLONE_AUTH_KEY='" + pair + "'\n", want: s3.ErrNotInstalled},
		{name: "no key pairs", settings: good, cert: true, want: s3.ErrNotInstalled},
		{name: "unquoted pair", settings: good, cert: true, auth: "RCLONE_AUTH_KEY=" + testKeyID + "," + testSecret + "\n", message: "auth.env is malformed"},
		{name: "empty pairs", settings: good, cert: true, auth: "RCLONE_AUTH_KEY=''\n", message: "auth.env is malformed"},
		{name: "second line", settings: good, cert: true, auth: "RCLONE_AUTH_KEY='" + pair + "'\nOTHER=1\n", message: "auth.env is malformed"},
	}
	for _, c := range cases {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "settings.env"), c.settings)
		if c.auth != "" {
			writeFile(t, filepath.Join(dir, "auth.env"), c.auth)
		}
		if c.cert {
			writeFile(t, filepath.Join(dir, "tls.crt"), "certificate")
		}
		_, err := s3.Config{Settings: filepath.Join(dir, "settings.env"), Dir: dir}.Load()
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) || !strings.Contains(err.Error(), c.message) {
			t.Errorf("%s: got %v, want %v %q", c.name, err, c.want, c.message)
		}
		if err != nil && strings.Contains(err.Error(), testSecret) {
			t.Errorf("%s: the error holds the secret", c.name)
		}
	}
}

func TestSetupReadsTheLastValueAndEveryKeyID(t *testing.T) {
	b := newS3Bench(t)
	raw, err := os.ReadFile(b.cfg.Settings)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, b.cfg.Settings, "S3_SHARE=Old\n"+string(raw))
	setup, err := b.cfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	if setup.Share != "S3" || len(setup.Hosts) != 2 || strings.Join(setup.KeyIDs, " ") != testKeyID+" "+otherKeyID || setup.Secret != testSecret {
		t.Errorf("got share %q, hosts %v, key ids %v", setup.Share, setup.Hosts, setup.KeyIDs)
	}
	if _, err := (s3.Config{Settings: filepath.Join(t.TempDir(), "none"), Dir: b.cfg.Dir}).Load(); !errors.Is(err, s3.ErrNotConfigured) {
		t.Errorf("no settings file: got %v", err)
	}
	if _, err := (s3.Config{Settings: t.TempDir(), Dir: b.cfg.Dir}).Load(); err == nil || errors.Is(err, s3.ErrNotConfigured) {
		t.Errorf("settings that cannot be read: got %v", err)
	}
	if err := os.Mkdir(filepath.Join(t.TempDir(), "auth.env"), 0o700); err != nil {
		t.Fatal(err)
	}
	unreadable := t.TempDir()
	if err := os.Mkdir(filepath.Join(unreadable, "auth.env"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(unreadable, "tls.crt"), "certificate")
	if _, err := (s3.Config{Settings: b.cfg.Settings, Dir: unreadable}).Load(); err == nil || errors.Is(err, s3.ErrNotInstalled) {
		t.Errorf("key pairs that cannot be read: got %v", err)
	}
}
