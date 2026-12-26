package release

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

const latestV3 = `{"tag_name":"v0.3.0","html_url":"https://github.com/tommy31/unas-pro-kit/releases/tag/v0.3.0","published_at":"2026-12-26T20:21:59Z"}`

// publisher serves the description of the latest release, and records how it was asked.
type publisher struct {
	srv    *httptest.Server
	status int
	body   string
	agent  string
}

// newPublisher starts a server that answers with a body the test sets.
func newPublisher(t *testing.T) *publisher {
	t.Helper()
	p := &publisher{status: http.StatusOK, body: latestV3}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p.agent = req.Header.Get("User-Agent")
		w.WriteHeader(p.status)
		_, _ = w.Write([]byte(p.body))
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// serviceOf returns the releases of a kit built from installed, read at the publisher.
func serviceOf(p *publisher, installed string) *Service {
	s := New(installed, p.srv.URL)
	s.Now = testkit.FixedNow
	return s
}

// TestStatusBeforeAnyLook checks that the page gets the release installed
// and nothing else while no look was made.
func TestStatusBeforeAnyLook(t *testing.T) {
	got := serviceOf(newPublisher(t), "v0.2.0").Status()
	if got.Installed != "v0.2.0" || got.Latest != "" || got.CheckedAt != nil || got.UpdateAvailable || got.Error != "" {
		t.Errorf("got %+v, want the installed release alone", got)
	}
}

// TestCheckFindsTheLatestRelease checks what a look keeps, and that the
// request names the kit and nothing else.
func TestCheckFindsTheLatestRelease(t *testing.T) {
	p := newPublisher(t)
	s := serviceOf(p, "v0.2.0-48-gfc1d1e6")
	if err := s.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := s.Status()
	if got.Latest != "v0.3.0" || !got.UpdateAvailable || got.URL != "https://github.com/tommy31/unas-pro-kit/releases/tag/v0.3.0" {
		t.Errorf("got %+v, want v0.3.0 available", got)
	}
	if got.PublishedAt == nil || !got.PublishedAt.Equal(time.Date(2026, 12, 26, 20, 21, 59, 0, time.UTC)) || got.CheckedAt == nil || !got.CheckedAt.Equal(testkit.FixedNow()) {
		t.Errorf("dates: got %+v", got)
	}
	if p.agent != "unas-pro-kit" {
		t.Errorf("user agent %q, want the name of the kit alone", p.agent)
	}
}

// TestUpdateAvailable checks which installed builds are behind the latest release.
func TestUpdateAvailable(t *testing.T) {
	for installed, want := range map[string]bool{
		"v0.2.0": true, "v0.2.9": true, "v0.3.0": false, "v0.3.0-2-gabc1234": false, "v0.10.0": false, "v1.0.0": false,
		"dev": false, "": false, "fc1d1e6": false,
	} {
		s := serviceOf(newPublisher(t), installed)
		if err := s.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := s.Status().UpdateAvailable; got != want {
			t.Errorf("installed %q: update available %v, want %v", installed, got, want)
		}
	}
}

// TestCheckFailuresAreKept checks every answer a look refuses, and that
// the release found before stays next to the failure.
func TestCheckFailuresAreKept(t *testing.T) {
	cases := map[string]func(p *publisher){
		"the server answered 403": func(p *publisher) { p.status = http.StatusForbidden },
		"read the latest release": func(p *publisher) { p.body = `{"tag_name":` },
		"not a version of the kit": func(p *publisher) {
			p.body = `{"tag_name":"csi-driver-v0.2.0","html_url":"https://github.com/x"}`
		},
		"not on GitHub": func(p *publisher) { p.body = `{"tag_name":"v9.9.9","html_url":"https://example.com/x"}` },
	}
	for want, breakAnswer := range cases {
		p := newPublisher(t)
		s := serviceOf(p, "v0.2.0")
		if err := s.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
		breakAnswer(p)
		err := s.Check(context.Background())
		got := s.Status()
		if err == nil || !strings.Contains(got.Error, want) || got.Latest != "v0.3.0" || !got.UpdateAvailable {
			t.Errorf("%s: got error %v and %+v, want the failure kept next to v0.3.0", want, err, got)
		}
	}
	unreachable := serviceOf(newPublisher(t), "v0.2.0")
	unreachable.URL = "http://127.0.0.1:1/none"
	if err := unreachable.Check(context.Background()); err == nil || unreachable.Status().Latest != "" {
		t.Errorf("a server that does not listen: got %v", err)
	}
	unreachable.URL = "://"
	if err := unreachable.Check(context.Background()); err == nil {
		t.Error("a bad address gave no error")
	}
}

// TestRouteAnswersTheStatus checks the JSON of the route.
func TestRouteAnswersTheStatus(t *testing.T) {
	s := serviceOf(newPublisher(t), "v0.2.0")
	if err := s.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	Handler{Releases: s}.Routes(mux)
	status, body := testkit.Call(t, mux, http.MethodGet, Route, "", nil)
	if status != http.StatusOK || !strings.Contains(body, `"installed":"v0.2.0","latest":"v0.3.0"`) || !strings.Contains(body, `"updateAvailable":true`) {
		t.Errorf("got %d %s", status, body)
	}
}
