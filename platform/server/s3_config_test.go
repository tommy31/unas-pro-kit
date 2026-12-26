package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		{name: "no share", settings: "S3_SHARE=\nS3_PORT=9000\nS3_HOSTS=\n", want: errS3NotConfigured},
		{name: "no hosts", settings: "S3_SHARE=S3\nS3_PORT=9000\n", want: errS3NotConfigured},
		{name: "bad port", settings: "S3_SHARE=S3\nS3_PORT=90\nS3_HOSTS=nas.lan\n", message: "malformed"},
		{name: "bad share", settings: "S3_SHARE=../x\nS3_PORT=9000\nS3_HOSTS=nas.lan\n", message: "malformed"},
		{name: "bad host", settings: "S3_SHARE=S3\nS3_PORT=9000\nS3_HOSTS=nas.lan,bad host\n", message: "malformed"},
		{name: "no certificate", settings: good, auth: "RCLONE_AUTH_KEY='" + pair + "'\n", want: errS3NotInstalled},
		{name: "no key pairs", settings: good, cert: true, want: errS3NotInstalled},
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
		_, err := s3Config{settings: filepath.Join(dir, "settings.env"), dir: dir}.load()
		if err == nil || (c.want != nil && err != c.want) || !strings.Contains(err.Error(), c.message) {
			t.Errorf("%s: got %v, want %v %q", c.name, err, c.want, c.message)
		}
		if err != nil && strings.Contains(err.Error(), testSecret) {
			t.Errorf("%s: the error holds the secret", c.name)
		}
	}
}

func TestSetupReadsTheLastValueAndEveryKeyID(t *testing.T) {
	b := newS3Bench(t)
	raw, err := os.ReadFile(b.cfg.settings)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, b.cfg.settings, "S3_SHARE=Old\n"+string(raw))
	setup, err := b.cfg.load()
	if err != nil {
		t.Fatal(err)
	}
	if setup.share != "S3" || len(setup.hosts) != 2 || strings.Join(setup.keyIDs, " ") != testKeyID+" "+otherKeyID || setup.secret != testSecret {
		t.Errorf("got share %q, hosts %v, key ids %v", setup.share, setup.hosts, setup.keyIDs)
	}
	if _, err := (s3Config{settings: filepath.Join(t.TempDir(), "none"), dir: b.cfg.dir}).load(); err != errS3NotConfigured {
		t.Errorf("no settings file: got %v", err)
	}
	if _, err := (s3Config{settings: t.TempDir(), dir: b.cfg.dir}).load(); err == nil || err == errS3NotConfigured {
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
	if _, err := (s3Config{settings: b.cfg.settings, dir: unreadable}).load(); err == nil || err == errS3NotInstalled {
		t.Errorf("key pairs that cannot be read: got %v", err)
	}
}
