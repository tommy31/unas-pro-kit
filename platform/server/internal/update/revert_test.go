package update

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// after returns a NAS that runs v0.4.0 since an update that replaced the release before.
func after(t *testing.T, p *publisher, before string) *nas {
	t.Helper()
	n := newNAS(t, p)
	n.updater.Installed = "v0.4.0"
	write(t, filepath.Join(n.dir, VersionFile), "v0.4.0\n")
	if before != "" {
		write(t, filepath.Join(n.dir, previousDir, VersionFile), before+"\n")
	}
	return n
}

// TestBefore checks which release a kit can go back to.
func TestBefore(t *testing.T) {
	for told, want := range map[string]string{
		"v0.3.5": "v0.3.5", "v0.3.3": "v0.3.3", "v0.3.2": "", "v0.4.0": "", "v0.5.0": "", "v0.3.5-2-gabc": "", "../../etc": "", "": "",
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, previousDir, VersionFile), told+"\n")
		if got, err := Before(dir, "v0.4.0-3-gabcdef0"); err != nil || got != want {
			t.Errorf("release before %q: got %q, %v, want %q", told, got, err, want)
		}
	}
	if got, err := Before(t.TempDir(), "v0.4.0"); err != nil || got != "" {
		t.Errorf("no update yet: got %q, %v", got, err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, previousDir, VersionFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Before(dir, "v0.4.0"); err == nil {
		t.Error("a release before that cannot be read gave no error")
	}
}

// TestRunGoesBackToTheReleaseBefore checks the whole way back: the release
// before is downloaded, verified and installed, and the request names none.
func TestRunGoesBackToTheReleaseBefore(t *testing.T) {
	p := newPublisher(t)
	p.publish("v0.3.5", pack(t, releaseOf("v0.3.5")...))
	n := after(t, p, "v0.3.5")
	if err := n.updater.Run(context.Background(), RevertRequest); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"install.sh": "install v0.3.5", "ui/unas-kitd": "binary v0.3.5", VersionFile: "v0.3.5\n", "settings.env": "POOL_UUID=1",
		"previous/install.sh": "install v0.3.0", "previous/" + VersionFile: "v0.4.0\n",
	} {
		if got := read(t, filepath.Join(n.dir, name)); got != want {
			t.Errorf("%s holds %q, want %q", name, got, want)
		}
	}
	if got := n.state(t); got.State != Done || got.Version != "v0.3.5" || !got.Revert {
		t.Errorf("state %+v, want a way back to v0.3.5 done", got)
	}
	if again, err := Before(n.dir, "v0.3.5"); err != nil || again != "" {
		t.Errorf("after the way back the kit could go back to %q (%v): want one step only", again, err)
	}
}

// TestRunRefusesAWayBackWithoutAReleaseBefore checks that nothing changes
// when no update named a release to go back to, or one too old.
func TestRunRefusesAWayBackWithoutAReleaseBefore(t *testing.T) {
	p := newPublisher(t)
	p.publish("v0.3.2", pack(t, releaseOf("v0.3.2")...))
	for _, before := range []string{"", "v0.3.2", "v0.9.0"} {
		n := after(t, p, before)
		err := n.updater.Run(context.Background(), RevertRequest)
		if err == nil || !strings.Contains(err.Error(), "no release to go back to") {
			t.Errorf("release before %q: got %v", before, err)
		}
		if got := n.state(t); got.State != Failed || !got.Revert || len(n.installs) != 0 {
			t.Errorf("release before %q: state %+v, %d installs", before, got, len(n.installs))
		}
		if got := read(t, filepath.Join(n.dir, "install.sh")); got != "install v0.3.0" {
			t.Errorf("release before %q: the kit changed: %q", before, got)
		}
	}
}

// TestAFailureKeepsTheWayBackOpen checks that a way back, or an update,
// that is taken back leaves the release before named.
func TestAFailureKeepsTheWayBackOpen(t *testing.T) {
	p := newPublisher(t)
	p.publish("v0.3.5", pack(t, releaseOf("v0.3.5")...))
	p.publish("v0.5.0", pack(t, releaseOf("v0.5.0")...))
	for _, asked := range []string{RevertRequest, "v0.5.0"} {
		n := after(t, p, "v0.3.5")
		n.installErr = []error{errors.New("install.sh failed")}
		if err := n.updater.Run(context.Background(), asked); err == nil || !strings.Contains(err.Error(), "is back in place") {
			t.Fatalf("%s: got %v, want the release taken back", asked, err)
		}
		if before, err := Before(n.dir, "v0.4.0"); err != nil || before != "v0.3.5" {
			t.Errorf("%s: the kit can go back to %q (%v), want v0.3.5 still", asked, before, err)
		}
		if got := read(t, filepath.Join(n.dir, VersionFile)); got != "v0.4.0\n" {
			t.Errorf("%s: the kit tells %q, want v0.4.0 back", asked, got)
		}
	}
}

// TestRevertLeavesARequestThatNamesNoRelease checks the route of the way
// back: what it leaves, what the page is told, and what it refuses.
func TestRevertLeavesARequestThatNamesNoRelease(t *testing.T) {
	page, r := pageOf(t, "v0.4.0")
	if status, body := testkit.Call(t, page, http.MethodGet, Route, "", nil); status != http.StatusOK || !strings.Contains(body, `"revertTo":""`) {
		t.Errorf("a kit without directory: got %d %s", status, body)
	}
	r.Dir = t.TempDir()
	if status, _ := testkit.Call(t, page, http.MethodPost, RevertRoute, `{"version":"v0.2.9"}`, nil); status != http.StatusConflict {
		t.Errorf("no release before: got %d, want 409", status)
	}
	write(t, filepath.Join(r.Dir, previousDir, VersionFile), "v0.2.9\n")
	if got := r.RevertTo(); got != "" {
		t.Errorf("a release before the first that can be gone back to: %q", got)
	}
	r.Releases = installed("v0.4.0")
	write(t, filepath.Join(r.Dir, previousDir, VersionFile), "v0.3.5\n")
	if status, body := testkit.Call(t, page, http.MethodGet, Route, "", nil); status != http.StatusOK || !strings.Contains(body, `"revertTo":"v0.3.5"`) {
		t.Errorf("got %d %s, want the release before", status, body)
	}
	for _, body := range []string{`{"version":"v0.3.4"}`, `{"version":"revert"}`, `{"version":""}`, `{"version":1}`, `not json`} {
		if status, _ := testkit.Call(t, page, http.MethodPost, RevertRoute, body, nil); status != http.StatusConflict && status != http.StatusBadRequest {
			t.Errorf("%s: got %d, want a refusal", body, status)
		}
	}
	if status, _ := testkit.Call(t, page, http.MethodPost, RevertRoute, `{"version":"v0.3.5"}`, map[string]string{"X-UserRole": "viewer"}); status != http.StatusForbidden {
		t.Errorf("another role: got %d, want 403", status)
	}
	if _, err := os.Stat(r.RequestFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused way back left a request: %v", err)
	}
	status, body := testkit.Call(t, page, http.MethodPost, RevertRoute, `{"version":"v0.3.5"}`, nil)
	if status != http.StatusOK || !strings.Contains(body, `"version":"v0.3.5","state":"running","step":"asked"`) || !strings.Contains(body, `"revert":true`) {
		t.Fatalf("got %d %s, want the way back asked", status, body)
	}
	if got := read(t, r.RequestFile); got != "revert\n" {
		t.Errorf("the request holds %q, want no release named", got)
	}
	if got := r.Current(); got.State != Running || got.Version != "v0.3.5" || !got.Revert {
		t.Errorf("while asked: %+v", got)
	}
	if status, _ := testkit.Call(t, page, http.MethodPost, RevertRoute, `{"version":"v0.3.5"}`, nil); status != http.StatusConflict {
		t.Errorf("a second way back while one is asked: got %d, want 409", status)
	}
	if asked, err := TakeRequest(r.RequestFile); err != nil || asked != RevertRequest {
		t.Errorf("the unit reads %q, %v", asked, err)
	}
	r.RequestFile = filepath.Join(r.Dir, "absent", "request")
	if _, err := r.Revert("v0.3.5"); err == nil {
		t.Error("a request that cannot be left gave no error")
	}
	unreadable := t.TempDir()
	if err := os.MkdirAll(filepath.Join(unreadable, previousDir, VersionFile), 0o700); err != nil {
		t.Fatal(err)
	}
	r.Dir = unreadable
	if got := r.RevertTo(); got != "" {
		t.Errorf("a release before that cannot be read: %q", got)
	}
	n := newNAS(t, newPublisher(t))
	n.updater.Dir = unreadable
	if err := n.updater.Run(context.Background(), RevertRequest); err == nil || !strings.Contains(err.Error(), "read the release before") {
		t.Errorf("the unit, with a release before it cannot read: %v", err)
	}
	keepBefore(filepath.Join(unreadable, previousDir, VersionFile, "x"), []byte("v0.3.5\n"))
}
