package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// member is one entry of a test archive.
type member struct {
	name, body string
	mode       int64
	kind       byte
}

// pack returns a gzip tar archive of the members.
func pack(t *testing.T, members ...member) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		kind := m.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		header := &tar.Header{Name: m.name, Mode: m.mode, Typeflag: kind, Size: int64(len(m.body))}
		if kind != tar.TypeReg {
			header.Linkname, header.Size = m.body, 0
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			_, _ = tw.Write([]byte(m.body))
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	return out.Bytes()
}

// releaseOf returns the members of a release of the kit, as package.sh makes it.
func releaseOf(version string) []member {
	return withManifest(
		member{name: "install.sh", body: "install " + version, mode: 0o755},
		member{name: "added.sh", body: "added " + version, mode: 0o755},
		member{name: "ui/", kind: tar.TypeDir, mode: 0o755},
		member{name: "ui/unas-kitd", body: "binary " + version, mode: 0o755},
		member{name: "units/unas-kitd.service", body: "unit " + version, mode: 0o644},
		member{name: "nginx/shared-runnable-iscsi-api.conf", body: "rule " + version, mode: 0o644},
		member{name: VersionFile, body: version + "\n", mode: 0o644},
	)
}

// withManifest returns the members with the manifest that lists their files, and itself.
func withManifest(members ...member) []member {
	names := []string{ManifestFile}
	for _, m := range members {
		if m.kind == 0 {
			names = append(names, m.name)
		}
	}
	return append(members, member{name: ManifestFile, body: strings.Join(names, "\n") + "\n", mode: 0o644})
}

// publisher serves the files of releases over HTTPS, signed with its key.
type publisher struct {
	srv   *httptest.Server
	key   ed25519.PrivateKey
	files map[string][]byte
}

// newPublisher starts a publisher with a new key.
func newPublisher(t *testing.T) *publisher {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &publisher{key: key, files: map[string][]byte{}}
	p.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, ok := p.files[req.URL.Path]
		if !ok {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// publish serves an archive as the release version, with its signed sums.
func (p *publisher) publish(version string, archive []byte) {
	sum := sha256.Sum256(archive)
	sums := []byte(hex.EncodeToString(sum[:]) + "  " + archiveName(version) + "\n")
	p.files["/"+version+"/"+archiveName(version)] = archive
	p.files["/"+version+"/SHA256SUMS"] = sums
	p.files["/"+version+"/SHA256SUMS.sig"] = ed25519.Sign(p.key, sums)
}

// keyPEM returns a public key the way the kit keeps it.
func keyPEM(t *testing.T, public any) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// write puts a file of the test in place, with its directories.
func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// read returns a file of the test, or "<none>" when it is not there.
func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "<none>"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// nas is a NAS with the release v0.3.0 of the kit, and what the update did to it.
type nas struct {
	dir      string
	updater  *Updater
	installs []string
	// installErr and healthErr are what install.sh and the health check answer, call after call.
	installErr, healthErr []error
	checks                int
}

// newNAS returns a NAS that trusts the key of the publisher and reads its releases there.
func newNAS(t *testing.T, p *publisher) *nas {
	t.Helper()
	n := &nas{dir: t.TempDir()}
	write(t, filepath.Join(n.dir, KeyFile), string(keyPEM(t, p.key.Public())))
	write(t, filepath.Join(n.dir, "install.sh"), "install v0.3.0")
	write(t, filepath.Join(n.dir, "ui", "unas-kitd"), "binary v0.3.0")
	write(t, filepath.Join(n.dir, "settings.env"), "POOL_UUID=1")
	n.updater = &Updater{
		Installed: "v0.3.0", Dir: n.dir, Source: p.srv.URL, Client: p.srv.Client(), ArchiveLimit: 1 << 20,
		StateFile: filepath.Join(t.TempDir(), "state"), Now: testkit.FixedNow,
		Install: func(context.Context) error {
			n.installs = append(n.installs, read(t, filepath.Join(n.dir, "install.sh")))
			return next(n.installErr, len(n.installs))
		},
		Healthy: func(context.Context) error {
			n.checks++
			return next(n.healthErr, n.checks)
		},
	}
	return n
}

// next returns the answer of the call number n, nil past the last one.
func next(answers []error, n int) error {
	if n > len(answers) {
		return nil
	}
	return answers[n-1]
}

// state returns what the update last told.
func (n *nas) state(t *testing.T) State {
	t.Helper()
	var s State
	if err := json.Unmarshal([]byte(read(t, n.updater.StateFile)), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// untouched fails when the kit of the NAS is not the release v0.3.0 it had.
func (n *nas) untouched(t *testing.T) {
	t.Helper()
	for name, want := range map[string]string{
		"install.sh": "install v0.3.0", "ui/unas-kitd": "binary v0.3.0", "settings.env": "POOL_UUID=1",
		"added.sh": "<none>", "units/unas-kitd.service": "<none>", VersionFile: "<none>", ManifestFile: "<none>",
	} {
		if got := read(t, filepath.Join(n.dir, name)); got != want {
			t.Errorf("%s holds %q, want %q", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(n.dir, stagingDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the downloaded release is still there: %v", err)
	}
}

// TestRunInstallsASignedRelease checks the whole way: the files in place,
// those they replace kept, the settings left, install.sh run once.
func TestRunInstallsASignedRelease(t *testing.T) {
	p := newPublisher(t)
	p.publish("v0.4.0", pack(t, releaseOf("v0.4.0")...))
	n := newNAS(t, p)
	if err := n.updater.Run(context.Background(), "v0.4.0"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"install.sh": "install v0.4.0", "ui/unas-kitd": "binary v0.4.0", "added.sh": "added v0.4.0",
		"units/unas-kitd.service": "unit v0.4.0", VersionFile: "v0.4.0\n", "settings.env": "POOL_UUID=1",
		"previous/install.sh": "install v0.3.0", "previous/ui/unas-kitd": "binary v0.3.0", "previous/added.sh": "<none>",
	} {
		if got := read(t, filepath.Join(n.dir, name)); got != want {
			t.Errorf("%s holds %q, want %q", name, got, want)
		}
	}
	info, err := os.Stat(filepath.Join(n.dir, "ui", "unas-kitd"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("the binary has mode %v, want 0755", info.Mode())
	}
	if len(n.installs) != 1 || n.installs[0] != "install v0.4.0" {
		t.Errorf("install.sh ran as %q, want the one of v0.4.0 once", n.installs)
	}
	if got := n.state(t); got.State != Done || got.Version != "v0.4.0" || got.Error != "" || !got.At.Equal(testkit.FixedNow()) {
		t.Errorf("state %+v, want done for v0.4.0", got)
	}
	if _, err := os.Stat(filepath.Join(n.dir, stagingDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the downloaded release is still there: %v", err)
	}
}

// TestRunRefusesWhatIsNotTheSignedRelease checks that nothing of the kit
// changes, and that install.sh never runs, for a release that is not the
// one the key of the releases signed.
func TestRunRefusesWhatIsNotTheSignedRelease(t *testing.T) {
	good := pack(t, releaseOf("v0.4.0")...)
	cases := []struct {
		name    string
		version string
		spoil   func(t *testing.T, p *publisher, n *nas)
		want    string
	}{
		{"a signature of another key", "v0.4.0", func(_ *testing.T, p *publisher, _ *nas) {
			_, other, _ := ed25519.GenerateKey(rand.Reader)
			p.files["/v0.4.0/SHA256SUMS.sig"] = ed25519.Sign(other, p.files["/v0.4.0/SHA256SUMS"])
		}, "not signed by the key"},
		{"a signature that is not one", "v0.4.0", func(_ *testing.T, p *publisher, _ *nas) {
			p.files["/v0.4.0/SHA256SUMS.sig"] = []byte("short")
		}, "not signed by the key"},
		{"sums changed after the signature", "v0.4.0", func(_ *testing.T, p *publisher, _ *nas) {
			p.files["/v0.4.0/SHA256SUMS"] = append(bytes.Clone(p.files["/v0.4.0/SHA256SUMS"]), '\n')
		}, "not signed by the key"},
		{"an archive changed after the signature", "v0.4.0", func(t *testing.T, p *publisher, _ *nas) {
			p.files["/v0.4.0/"+archiveName("v0.4.0")] = pack(t, member{name: "install.sh", body: "evil"})
		}, "does not have the SHA-256"},
		{"the signed release v0.3.1 served as v0.4.0", "v0.4.0", func(t *testing.T, p *publisher, _ *nas) {
			p.publish("v0.3.1", pack(t, releaseOf("v0.3.1")...))
			for _, name := range []string{"SHA256SUMS", "SHA256SUMS.sig"} {
				p.files["/v0.4.0/"+name] = p.files["/v0.3.1/"+name]
			}
			p.files["/v0.4.0/"+archiveName("v0.4.0")] = p.files["/v0.3.1/"+archiveName("v0.3.1")]
		}, "not of unas-pro-kit-v0.4.0.tar.gz"},
		{"signed sums of two archives", "v0.4.0", func(_ *testing.T, p *publisher, _ *nas) {
			sums := append(bytes.Clone(p.files["/v0.4.0/SHA256SUMS"]), p.files["/v0.4.0/SHA256SUMS"]...)
			p.files["/v0.4.0/SHA256SUMS"], p.files["/v0.4.0/SHA256SUMS.sig"] = sums, ed25519.Sign(p.key, sums)
		}, "do not hold one archive"},
		{"signed sums without a SHA-256", "v0.4.0", func(_ *testing.T, p *publisher, _ *nas) {
			sums := []byte("abc  " + archiveName("v0.4.0") + "\n")
			p.files["/v0.4.0/SHA256SUMS"], p.files["/v0.4.0/SHA256SUMS.sig"] = sums, ed25519.Sign(p.key, sums)
		}, "do not hold a SHA-256"},
		{"an archive that tells another release", "v0.4.0", func(t *testing.T, p *publisher, _ *nas) {
			p.publish("v0.4.0", pack(t, releaseOf("v0.9.9")...))
		}, `holds the release "v0.9.9"`},
		{"an archive that tells no release", "v0.4.0", func(t *testing.T, p *publisher, _ *nas) {
			p.publish("v0.4.0", pack(t, member{name: "install.sh", body: "x"}))
		}, "does not tell its release"},
		{"a file that is not an archive", "v0.4.0", func(_ *testing.T, p *publisher, _ *nas) {
			p.publish("v0.4.0", []byte("not gzip"))
		}, "read the archive"},
		{"an archive over the size allowed", "v0.4.0", func(_ *testing.T, _ *publisher, n *nas) {
			n.updater.ArchiveLimit = 16
		}, "is over 16 bytes"},
		{"sums over the size allowed", "v0.4.0", func(_ *testing.T, p *publisher, _ *nas) {
			p.files["/v0.4.0/SHA256SUMS"] = make([]byte, maxSumsBytes+1)
		}, "is over 4096 bytes"},
		{"a release that is not published", "v0.5.0", func(*testing.T, *publisher, *nas) {}, "the server answered 404"},
		{"no signature published", "v0.4.0", func(_ *testing.T, p *publisher, _ *nas) {
			delete(p.files, "/v0.4.0/SHA256SUMS.sig")
		}, "the server answered 404"},
		{"the release installed", "v0.3.0", func(*testing.T, *publisher, *nas) {}, "not newer"},
		{"an older release", "v0.2.9", func(*testing.T, *publisher, *nas) {}, "not newer"},
		{"a version with a path", "v0.4.0/../x", func(*testing.T, *publisher, *nas) {}, "does not name a release"},
		{"a pre-release", "v0.4.0-rc.1", func(*testing.T, *publisher, *nas) {}, "does not name a release"},
		{"a source that is not HTTPS", "v0.4.0", func(_ *testing.T, p *publisher, n *nas) {
			n.updater.Source = strings.Replace(p.srv.URL, "https://", "http://", 1)
		}, "HTTPS only"},
		{"no key on the NAS", "v0.4.0", func(t *testing.T, _ *publisher, n *nas) {
			if err := os.Remove(filepath.Join(n.dir, KeyFile)); err != nil {
				t.Fatal(err)
			}
		}, "read the key of the releases"},
		{"a key that is not PEM", "v0.4.0", func(t *testing.T, _ *publisher, n *nas) {
			write(t, filepath.Join(n.dir, KeyFile), "not a key")
		}, "not a public key in PEM"},
		{"a key that is not a key", "v0.4.0", func(t *testing.T, _ *publisher, n *nas) {
			write(t, filepath.Join(n.dir, KeyFile), string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("x")})))
		}, "read the key of the releases"},
		{"a key that is not Ed25519", "v0.4.0", func(t *testing.T, _ *publisher, n *nas) {
			other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(n.dir, KeyFile), string(keyPEM(t, &other.PublicKey)))
		}, "not an Ed25519 key"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newPublisher(t)
			p.publish("v0.4.0", good)
			n := newNAS(t, p)
			c.spoil(t, p, n)
			err := n.updater.Run(context.Background(), c.version)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a refusal with %q", err, c.want)
			}
			n.untouched(t)
			if len(n.installs) != 0 {
				t.Errorf("install.sh ran %d times, want none", len(n.installs))
			}
			if got := n.state(t); got.State != Failed || !strings.Contains(got.Error, c.want) {
				t.Errorf("state %+v, want failed with %q", got, c.want)
			}
		})
	}
}

// TestRunRefusesAnArchiveThatLeavesTheKit checks that a signed archive
// still writes nowhere but in the files of the kit.
func TestRunRefusesAnArchiveThatLeavesTheKit(t *testing.T) {
	cases := map[string]member{
		"a name that climbs":           {name: "../evil.sh", body: "x"},
		"a name that climbs from ui":   {name: "ui/../../evil.sh", body: "x"},
		"an absolute name":             {name: "/etc/cron.d/evil", body: "x"},
		"the settings of the NAS":      {name: "settings.env", body: "POOL_UUID=2"},
		"the saved targets":            {name: "saveconfig.json", body: "{}"},
		"a kernel module":              {name: "modules/5.10/evil.ko", body: "x"},
		"a file of the kept release":   {name: "previous/install.sh", body: "x"},
		"a link":                       {name: "ui/link", body: "/bin/sh", kind: tar.TypeSymlink},
		"a hard link":                  {name: "ui/link", body: "ui/unas-kitd", kind: tar.TypeLink},
		"a device":                     {name: "ui/disk", kind: tar.TypeBlock},
		"a directory outside the kit":  {name: "etc/", kind: tar.TypeDir},
		"a name that is not shortest":  {name: "ui//unas-kitd", body: "x"},
		"a script that is only a dot":  {name: ".sh", body: "x"},
		"the same file twice":          {name: "install.sh", body: "again"},
		"a plain file at the root":     {name: "README", body: "x"},
		"a file under a script's name": {name: "install.sh/x", body: "x"},
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			p := newPublisher(t)
			p.publish("v0.4.0", pack(t, append(releaseOf("v0.4.0"), bad)...))
			n := newNAS(t, p)
			err := n.updater.Run(context.Background(), "v0.4.0")
			if err == nil {
				t.Fatal("the archive was installed")
			}
			n.untouched(t)
			if len(n.installs) != 0 {
				t.Errorf("install.sh ran %d times, want none", len(n.installs))
			}
			if _, statErr := os.Stat(filepath.Join(filepath.Dir(n.dir), "evil.sh")); statErr == nil {
				t.Error("a file was written outside the kit")
			}
		})
	}
}

// TestUnpackRefusesTooManyFilesAndTooManyBytes checks the limits of an archive.
func TestUnpackRefusesTooManyFilesAndTooManyBytes(t *testing.T) {
	many := make([]member, maxMembers+1)
	for i := range many {
		many[i] = member{name: "ui/", kind: tar.TypeDir}
	}
	if err := unpack(bytes.NewReader(pack(t, many...)), t.TempDir()); err == nil || !strings.Contains(err.Error(), "more than 2000 files") {
		t.Errorf("got %v, want a refusal of the number of files", err)
	}
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "ui/big", Typeflag: tar.TypeReg, Size: maxUnpackedBytes + 1})
	_ = gz.Close()
	if err := unpack(&out, t.TempDir()); err == nil || !strings.Contains(err.Error(), "unpacks to more than") {
		t.Errorf("got %v, want a refusal of the size", err)
	}
	cut := pack(t, member{name: "ui/unas-kitd", body: "binary"})
	if err := unpack(bytes.NewReader(cut[:len(cut)/2]), t.TempDir()); err == nil {
		t.Error("an archive cut short was unpacked")
	}
}

// TestRunTakesBackAReleaseThatDoesNotInstall checks the way back: the files
// before in place, those added removed, install.sh of the release before run again.
func TestRunTakesBackAReleaseThatDoesNotInstall(t *testing.T) {
	failed := errors.New("exit status 1")
	cases := []struct {
		name                  string
		installErr, healthErr []error
		want                  string
	}{
		{"install.sh fails", []error{failed}, nil, "install the release v0.4.0: exit status 1; the release v0.3.0 is back in place"},
		{"the kit is broken after", nil, []error{nil, failed}, "the kit is broken with the release v0.4.0: exit status 1; the release v0.3.0 is back in place"},
		{"install.sh fails on the way back too", []error{failed, failed}, nil, "the files of v0.3.0 are back, but install.sh failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newPublisher(t)
			p.publish("v0.4.0", pack(t, releaseOf("v0.4.0")...))
			n := newNAS(t, p)
			n.installErr, n.healthErr = c.installErr, c.healthErr
			err := n.updater.Run(context.Background(), "v0.4.0")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			n.untouched(t)
			if len(n.installs) != 2 || n.installs[0] != "install v0.4.0" || n.installs[1] != "install v0.3.0" {
				t.Errorf("install.sh ran as %q, want the one of v0.4.0 then the one of v0.3.0", n.installs)
			}
			if got := n.state(t); got.State != Failed || got.Version != "v0.4.0" {
				t.Errorf("state %+v, want failed for v0.4.0", got)
			}
		})
	}
}

// TestRunKeepsAReleaseOnAKitThatWasBrokenBefore checks that a kit broken
// before the update does not refuse every release: one of them may repair it.
func TestRunKeepsAReleaseOnAKitThatWasBrokenBefore(t *testing.T) {
	p := newPublisher(t)
	p.publish("v0.4.0", pack(t, releaseOf("v0.4.0")...))
	n := newNAS(t, p)
	broken := errors.New("exit status 1")
	n.healthErr = []error{broken, broken}
	if err := n.updater.Run(context.Background(), "v0.4.0"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(n.dir, "install.sh")); got != "install v0.4.0" {
		t.Errorf("install.sh holds %q, want the one of v0.4.0", got)
	}
}

// TestRunTakesBackWhenAFileCannotBePlaced checks that a release that stops
// half-way leaves the files it had already replaced as they were.
func TestRunTakesBackWhenAFileCannotBePlaced(t *testing.T) {
	p := newPublisher(t)
	p.publish("v0.4.0", pack(t, releaseOf("v0.4.0")...))
	n := newNAS(t, p)
	// A directory where the release has a file: it cannot be replaced.
	if err := os.MkdirAll(filepath.Join(n.dir, "units", "unas-kitd.service"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := n.updater.Run(context.Background(), "v0.4.0")
	if err == nil || !strings.Contains(err.Error(), "is not a plain file") || !strings.Contains(err.Error(), "v0.3.0 is back in place") {
		t.Fatalf("got %v, want a refusal of the directory and the way back", err)
	}
	for name, want := range map[string]string{"install.sh": "install v0.3.0", "ui/unas-kitd": "binary v0.3.0", "added.sh": "<none>"} {
		if got := read(t, filepath.Join(n.dir, name)); got != want {
			t.Errorf("%s holds %q, want %q", name, got, want)
		}
	}
}

// TestTakeRequest checks that a request is read once.
func TestTakeRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-request")
	write(t, path, "v0.4.0\n")
	got, err := TakeRequest(path)
	if err != nil || got != "v0.4.0" {
		t.Fatalf("got %q, %v, want v0.4.0", got, err)
	}
	if _, err := TakeRequest(path); err == nil {
		t.Error("the request was answered twice")
	}
}

// TestOfNASReadsThePublishedReleases checks what the update of a NAS is
// made of, and that a redirection may not leave HTTPS.
func TestOfNASReadsThePublishedReleases(t *testing.T) {
	u := OfNAS("/persistent/unas-kit", "v0.3.0")
	if u.Source != Source || u.StateFile != StateFile || u.Installed != "v0.3.0" || u.ArchiveLimit != maxArchiveBytes {
		t.Errorf("got %+v", u)
	}
	plain, _ := http.NewRequest(http.MethodGet, "http://example.com/x", nil)
	if err := u.Client.CheckRedirect(plain, nil); !errors.Is(err, errNotHTTPS) {
		t.Errorf("a redirection to HTTP got %v, want a refusal", err)
	}
	secure, _ := http.NewRequest(http.MethodGet, "https://example.com/x", nil)
	if err := u.Client.CheckRedirect(secure, nil); err != nil {
		t.Errorf("a redirection to HTTPS got %v", err)
	}
	if err := u.Client.CheckRedirect(secure, make([]*http.Request, 5)); err == nil {
		t.Error("a sixth redirection was followed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := u.Install(ctx); err == nil {
		t.Error("install.sh of a NAS ran in a test")
	}
	if err := u.Healthy(ctx); err == nil {
		t.Error("the health check of a NAS ran in a test")
	}
}

// plain returns the files of a release without a manifest.
func plain(version string) []member {
	return []member{
		{name: "install.sh", body: "install " + version, mode: 0o755},
		{name: VersionFile, body: version + "\n", mode: 0o644},
	}
}

// TestRunRefusesAReleaseWhoseManifestIsNotItsFiles checks that a release
// says exactly which files it holds: the release after it removes by that list.
func TestRunRefusesAReleaseWhoseManifestIsNotItsFiles(t *testing.T) {
	manifest := func(names ...string) member {
		return member{name: ManifestFile, body: strings.Join(names, "\n") + "\n", mode: 0o644}
	}
	cases := []struct {
		name    string
		members []member
		want    string
	}{
		{"no manifest", plain("v0.4.0"), "has no manifest"},
		{"a file the manifest does not list", append(plain("v0.4.0"), manifest("install.sh", ManifestFile)), "holds VERSION, which its manifest does not list"},
		{"a file the manifest lists and the archive lacks", append(plain("v0.4.0"), manifest("install.sh", VersionFile, ManifestFile, "ghost.sh")), "lists files the archive does not hold"},
		{"the settings of the NAS in the manifest", append(plain("v0.4.0"), manifest("install.sh", VersionFile, ManifestFile, "settings.env")), "not a file of the kit"},
		{"a name that climbs in the manifest", append(plain("v0.4.0"), manifest("install.sh", VersionFile, ManifestFile, "../x.sh")), "not a file of the kit"},
		{"a file listed twice", append(plain("v0.4.0"), manifest("install.sh", VersionFile, ManifestFile, "install.sh")), "lists install.sh twice"},
		{"an empty manifest", append(plain("v0.4.0"), member{name: ManifestFile, mode: 0o644}), "not a file of the kit"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newPublisher(t)
			p.publish("v0.4.0", pack(t, c.members...))
			n := newNAS(t, p)
			err := n.updater.Run(context.Background(), "v0.4.0")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a refusal with %q", err, c.want)
			}
			n.untouched(t)
			if len(n.installs) != 0 {
				t.Errorf("install.sh ran %d times, want none", len(n.installs))
			}
		})
	}
}

// leavesOld gives the kit of a NAS a manifest and a file the release
// v0.4.0 no longer has, and makes its install.sh remove that file, as the
// real one does.
func leavesOld(t *testing.T, n *nas) {
	t.Helper()
	write(t, filepath.Join(n.dir, "old.sh"), "old v0.3.0")
	write(t, filepath.Join(n.dir, filepath.FromSlash(ManifestFile)), "install.sh\nold.sh\nremoved-before.sh\nui/unas-kitd\n"+ManifestFile+"\n")
	install := n.updater.Install
	n.updater.Install = func(ctx context.Context) error {
		if read(t, filepath.Join(n.dir, "install.sh")) == "install v0.4.0" {
			if err := os.Remove(filepath.Join(n.dir, "old.sh")); err != nil {
				t.Error(err)
			}
		}
		return install(ctx)
	}
}

// TestRunKeepsWhatAReleaseLeaves checks that a file the release no longer
// lists is kept before its installation removes it, and is put back when
// the release is taken back.
func TestRunKeepsWhatAReleaseLeaves(t *testing.T) {
	p := newPublisher(t)
	p.publish("v0.4.0", pack(t, releaseOf("v0.4.0")...))
	n := newNAS(t, p)
	leavesOld(t, n)
	if err := n.updater.Run(context.Background(), "v0.4.0"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"old.sh": "<none>", "previous/old.sh": "old v0.3.0", "previous/removed-before.sh": "<none>"} {
		if got := read(t, filepath.Join(n.dir, name)); got != want {
			t.Errorf("%s holds %q, want %q", name, got, want)
		}
	}
	if got := read(t, filepath.Join(n.dir, filepath.FromSlash(ManifestFile))); !strings.Contains(got, "added.sh") || strings.Contains(got, "old.sh") {
		t.Errorf("the manifest in place is %q, want the one of v0.4.0", got)
	}

	back := newNAS(t, p)
	leavesOld(t, back)
	back.installErr = []error{errors.New("exit status 1")}
	err := back.updater.Run(context.Background(), "v0.4.0")
	if err == nil || !strings.Contains(err.Error(), "v0.3.0 is back in place") {
		t.Fatalf("got %v, want the release taken back", err)
	}
	for name, want := range map[string]string{"old.sh": "old v0.3.0", "install.sh": "install v0.3.0", "added.sh": "<none>"} {
		if got := read(t, filepath.Join(back.dir, name)); got != want {
			t.Errorf("after the way back, %s holds %q, want %q", name, got, want)
		}
	}
	if got := read(t, filepath.Join(back.dir, filepath.FromSlash(ManifestFile))); !strings.Contains(got, "old.sh") {
		t.Errorf("after the way back, the manifest is %q, want the one of v0.3.0", got)
	}
}

// TestRunRefusesAKitWhoseManifestCannotBeUsed checks that a manifest in
// place that names something else than files of the kit stops the update
// before anything changes: nothing is removed by such a list.
func TestRunRefusesAKitWhoseManifestCannotBeUsed(t *testing.T) {
	p := newPublisher(t)
	p.publish("v0.4.0", pack(t, releaseOf("v0.4.0")...))
	for name, body := range map[string]string{
		"a name outside the kit": "install.sh\n../../etc/passwd\n",
		"the settings":           "install.sh\nsettings.env\n",
		"a manifest too long":    strings.Repeat("a.sh\n", maxManifestBytes/5+1),
	} {
		t.Run(name, func(t *testing.T) {
			n := newNAS(t, p)
			write(t, filepath.Join(n.dir, filepath.FromSlash(ManifestFile)), body)
			err := n.updater.Run(context.Background(), "v0.4.0")
			if err == nil || !strings.Contains(err.Error(), "the manifest of the kit installed cannot be used") {
				t.Fatalf("got %v, want a refusal of the manifest", err)
			}
			if got := read(t, filepath.Join(n.dir, "install.sh")); got != "install v0.3.0" || len(n.installs) != 0 {
				t.Errorf("install.sh holds %q and ran %d times, want the kit as it was", got, len(n.installs))
			}
		})
	}
}
