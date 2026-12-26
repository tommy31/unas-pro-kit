// Package release tells which release of the kit runs on the NAS and which
// is the latest published, so that a page can say when an update exists.
package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// CheckEvery is the time between two looks at the published releases:
	// the public API of GitHub allows few calls an hour from one address.
	CheckEvery = 6 * time.Hour
	// checkTimeout is how long one look may take.
	checkTimeout = 20 * time.Second
	// maxAnswerBytes is the size the description of a release may not exceed.
	maxAnswerBytes = 1 << 20
	// userAgent names the kit and nothing of the NAS it runs on.
	userAgent = "unas-pro-kit"
	// pagePrefix is where the page of a published release must be.
	pagePrefix = "https://github.com/"
)

// versionPattern is a release of the kit, or what git describes after one
// (v0.2.0-48-gfc1d1e6): the three numbers are what releases are ordered by.
var versionPattern = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.-]+)?$`)

// Status is what the page shows: the release installed, and the latest one
// found at the last look, with the reason when that look failed.
type Status struct {
	Installed       string     `json:"installed"`
	Latest          string     `json:"latest,omitempty"`
	URL             string     `json:"url,omitempty"`
	PublishedAt     *time.Time `json:"publishedAt,omitempty"`
	CheckedAt       *time.Time `json:"checkedAt,omitempty"`
	UpdateAvailable bool       `json:"updateAvailable"`
	Error           string     `json:"error,omitempty"`
}

// published is the latest release as its publisher describes it.
type published struct {
	Tag         string    `json:"tag_name"`
	Page        string    `json:"html_url"`
	PublishedAt time.Time `json:"published_at"`
}

// Service keeps the latest release found. Check looks for it; Status only
// reads what Check kept, so a page never waits for the network.
type Service struct {
	// Installed is the release this binary was built from.
	Installed string
	// URL describes the latest release, in the format of the GitHub API.
	URL    string
	Client *http.Client
	Now    func() time.Time

	mu        sync.Mutex
	latest    published
	checkedAt time.Time
	failure   string
}

// New returns the releases of a kit built from installed, read at url.
func New(installed, url string) *Service {
	return &Service{Installed: installed, URL: url, Client: &http.Client{Timeout: checkTimeout}, Now: time.Now}
}

// Check looks for the latest release and keeps it. A failure is kept too,
// next to the release found before.
func (s *Service) Check(ctx context.Context) error {
	found, err := s.fetch(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkedAt = s.Now()
	if err != nil {
		s.failure = err.Error()
		return err
	}
	s.latest, s.failure = found, ""
	return nil
}

// fetch reads the description of the latest release and refuses one that
// does not look like a release of the kit.
func (s *Service) fetch(ctx context.Context) (published, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return published{}, fmt.Errorf("ask for the latest release: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := s.Client.Do(req)
	if err != nil {
		return published{}, fmt.Errorf("ask for the latest release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return published{}, fmt.Errorf("ask for the latest release: the server answered %d", resp.StatusCode)
	}
	var found published
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswerBytes)).Decode(&found); err != nil {
		return published{}, fmt.Errorf("read the latest release: %w", err)
	}
	if _, ok := numbers(found.Tag); !ok {
		return published{}, errors.New("read the latest release: its name is not a version of the kit")
	}
	if !strings.HasPrefix(found.Page, pagePrefix) {
		return published{}, errors.New("read the latest release: its page is not on GitHub")
	}
	return found, nil
}

// Status returns the release installed and what the last look found.
func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := Status{Installed: s.Installed, Error: s.failure}
	if !s.checkedAt.IsZero() {
		at := s.checkedAt
		status.CheckedAt = &at
	}
	if s.latest.Tag == "" {
		return status
	}
	at := s.latest.PublishedAt
	status.Latest, status.URL, status.PublishedAt = s.latest.Tag, s.latest.Page, &at
	status.UpdateAvailable = newer(s.latest.Tag, s.Installed)
	return status
}

// numbers returns the three numbers of a version, and whether it has them.
func numbers(version string) ([3]int, bool) {
	parts := versionPattern.FindStringSubmatch(version)
	if parts == nil {
		return [3]int{}, false
	}
	var found [3]int
	for i := range found {
		n, err := strconv.Atoi(parts[i+1])
		if err != nil {
			return [3]int{}, false
		}
		found[i] = n
	}
	return found, true
}

// newer reports whether the release latest comes after the one installed.
// A build that names no release, as a development build, is never behind.
func newer(latest, installed string) bool {
	a, ok := numbers(latest)
	b, known := numbers(installed)
	if !ok || !known {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}
