package update

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/release"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// published is a kit that runs v0.3.0 and knows a latest release.
type published struct{ latest string }

// Status tells the release installed and the latest one, as the service of the releases does.
func (p published) Status() release.Status {
	return release.Status{Installed: "v0.3.0", Latest: p.latest, UpdateAvailable: release.Newer(p.latest, "v0.3.0")}
}

// installed is a kit that runs this release and knows no newer one.
type installed string

// Status tells the release installed alone.
func (i installed) Status() release.Status { return release.Status{Installed: string(i)} }

// pageOf returns the routes of the update for a kit whose latest release is
// given, and the requests behind them.
func pageOf(t *testing.T, latest string) (http.Handler, *Requests) {
	t.Helper()
	dir := t.TempDir()
	r := &Requests{
		Releases: published{latest}, Now: testkit.FixedNow,
		RequestFile: filepath.Join(dir, "update-request"), StateFile: filepath.Join(dir, "state"),
	}
	h := Handler{Requests: r, Changes: web.Changes{Roles: []string{"owner"}, Lock: &sync.Mutex{}}}
	mux := http.NewServeMux()
	h.ReadRoutes(mux)
	h.WriteRoutes(mux)
	return mux, r
}

// tell writes what the unit of the update would tell.
func tell(t *testing.T, r *Requests, state State) {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	write(t, r.StateFile, string(raw))
}

// TestAskLeavesTheRequestOfTheLatestRelease checks the request the unit of
// the update reads, and what the page is told until that unit starts.
func TestAskLeavesTheRequestOfTheLatestRelease(t *testing.T) {
	page, r := pageOf(t, "v0.4.0")
	if status, body := testkit.Call(t, page, http.MethodGet, Route, "", nil); status != http.StatusOK || !strings.Contains(body, `"state":""`) {
		t.Errorf("before any update: got %d %s, want no state", status, body)
	}
	status, body := testkit.Call(t, page, http.MethodPost, Route, `{"version":"v0.4.0"}`, nil)
	if status != http.StatusOK || !strings.Contains(body, `"version":"v0.4.0","state":"running","step":"asked"`) {
		t.Fatalf("got %d %s, want the update asked", status, body)
	}
	if got := read(t, r.RequestFile); got != "v0.4.0\n" {
		t.Errorf("the request holds %q, want v0.4.0", got)
	}
	if _, body := testkit.Call(t, page, http.MethodGet, Route, "", nil); !strings.Contains(body, `"version":"v0.4.0","state":"running","step":"asked"`) {
		t.Errorf("after the request: got %s, want the update asked", body)
	}
	if status, body := testkit.Call(t, page, http.MethodPost, Route, `{"version":"v0.4.0"}`, nil); status != http.StatusConflict || !strings.Contains(body, "in progress") {
		t.Errorf("a second request: got %d %s, want a conflict", status, body)
	}
	asked, err := TakeRequest(r.RequestFile)
	if err != nil || asked != "v0.4.0" {
		t.Errorf("the unit of the update reads %q, %v, want v0.4.0", asked, err)
	}
}

// TestAskRefusesWhatIsNotTheLatestNewerRelease checks that the page cannot
// ask for another release than the one the kit found, nor without the role
// and the token of a change.
func TestAskRefusesWhatIsNotTheLatestNewerRelease(t *testing.T) {
	cases := []struct {
		name, latest, body string
		headers            map[string]string
		want               int
	}{
		{"an older release", "v0.4.0", `{"version":"v0.2.0"}`, nil, http.StatusConflict},
		{"a release the kit did not find", "v0.4.0", `{"version":"v0.5.0"}`, nil, http.StatusConflict},
		{"the release installed", "v0.3.0", `{"version":"v0.3.0"}`, nil, http.StatusConflict},
		{"no release found yet", "", `{"version":"v0.4.0"}`, nil, http.StatusConflict},
		{"a version with a path", "v0.4.0", `{"version":"v0.4.0/../x"}`, nil, http.StatusBadRequest},
		{"no version", "v0.4.0", `{}`, nil, http.StatusBadRequest},
		{"a body that is not JSON", "v0.4.0", `v0.4.0`, nil, http.StatusBadRequest},
		{"a role that may not change", "v0.4.0", `{"version":"v0.4.0"}`, map[string]string{"X-UserRole": "viewer"}, http.StatusForbidden},
		{"no CSRF token", "v0.4.0", `{"version":"v0.4.0"}`, map[string]string{"X-Provided-Csrf-Token": ""}, http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			page, r := pageOf(t, c.latest)
			if status, body := testkit.Call(t, page, http.MethodPost, Route, c.body, c.headers); status != c.want {
				t.Errorf("got %d %s, want %d", status, body, c.want)
			}
			if got := read(t, r.RequestFile); got != "<none>" {
				t.Errorf("a request was left: %q", got)
			}
		})
	}
}

// TestAskFailsWhenTheRequestCannotBeLeft checks the answer of a service
// that has no runtime directory.
func TestAskFailsWhenTheRequestCannotBeLeft(t *testing.T) {
	page, r := pageOf(t, "v0.4.0")
	r.RequestFile = filepath.Join(t.TempDir(), "missing", "update-request")
	if status, body := testkit.Call(t, page, http.MethodPost, Route, `{"version":"v0.4.0"}`, nil); status != http.StatusInternalServerError {
		t.Errorf("got %d %s, want 500", status, body)
	}
}

// TestCurrentTellsWhatTheUpdateTold checks the states the page reads.
func TestCurrentTellsWhatTheUpdateTold(t *testing.T) {
	_, r := pageOf(t, "v0.4.0")
	now := testkit.FixedNow()
	tell(t, r, State{Version: "v0.4.0", State: Running, Step: "install", At: now.Add(-time.Minute)})
	if got := r.Current(); got.State != Running || got.Step != "install" {
		t.Errorf("an update in progress: got %+v", got)
	}
	if _, err := r.Ask("v0.4.0"); err == nil || !strings.Contains(err.Error(), "the update to v0.4.0 is in progress") {
		t.Errorf("a request during an update: got %v, want a conflict", err)
	}
	tell(t, r, State{Version: "v0.4.0", State: Running, Step: "install", At: now.Add(-time.Hour)})
	if got := r.Current(); got.State != Failed || !strings.Contains(got.Error, "journalctl -u unas-kit-update") {
		t.Errorf("an update that stopped telling: got %+v, want failed", got)
	}
	tell(t, r, State{Version: "v0.4.0", State: Failed, Error: "not signed", At: now})
	if got := r.Current(); got.State != Failed || got.Error != "not signed" {
		t.Errorf("a failed update: got %+v", got)
	}
	if _, err := r.Ask("v0.4.0"); err != nil {
		t.Errorf("a request after a failed update: %v", err)
	}
	write(t, r.RequestFile, "not a version\n")
	if got := r.Current(); got.State != Running || got.Version != "" {
		t.Errorf("a request that names no release: got %+v, want asked with no version", got)
	}
	_, broken := pageOf(t, "v0.4.0")
	write(t, broken.StateFile, "{")
	if got := broken.Current(); got.State != Failed || !strings.Contains(got.Error, "cannot be read") {
		t.Errorf("a state that is not JSON: got %+v, want failed", got)
	}
}
