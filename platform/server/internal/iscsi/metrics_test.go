package iscsi

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unas-kitd/internal/lio"
	"unas-kitd/internal/storage"
	"unas-kitd/internal/testkit"
	"unas-kitd/internal/throughput"
)

// metricsSetup is a fake LIO tree, the metrics read from it, and a clock
// the test moves.
type metricsSetup struct {
	root, dir string
	m         *metrics
	at        time.Time
}

// newMetricsSetup builds the metrics of the fake LIO tree: no extent in any
// file, and a volume of 1000 bytes with 400 free.
func newMetricsSetup(t *testing.T) *metricsSetup {
	t.Helper()
	s := &metricsSetup{root: testkit.FakeLIO(t), at: testkit.FixedNow()}
	image, err := lio.ReadTrimmed(filepath.Join(s.root, "core", "fileio_0", "vm1", "udev_path"))
	if err != nil {
		t.Fatal(err)
	}
	s.dir = filepath.Dir(image)
	s.m = &metrics{
		lio:     lio.Reader{Root: s.root},
		extents: func(context.Context, string) ([]storage.Extent, error) { return nil, nil },
		volume:  func(string) (uint64, uint64, error) { return 1000, 400, nil },
		now:     func() time.Time { return s.at },
		history: throughput.NewHistory(),
	}
	return s
}

// session sets the counters of the session of a host on the test target.
func (s *metricsSetup) session(t *testing.T, host, read, write string) {
	t.Helper()
	stats := filepath.Join(s.root, "iscsi", testkit.Target, lio.PortalGroup, "acls", host, lio.SessionStats)
	testkit.Put(t, filepath.Join(stats, "txdata_octs"), read)
	testkit.Put(t, filepath.Join(stats, "rxdata_octs"), write)
}

// step moves the clock and takes one sample.
func (s *metricsSetup) step(t *testing.T, elapsed time.Duration) {
	t.Helper()
	s.at = s.at.Add(elapsed)
	if err := s.m.sample(); err != nil {
		t.Fatal(err)
	}
}

// read asks the route for the metrics, with the default range.
func (s *metricsSetup) read(t *testing.T) (int, metricsJSON) {
	t.Helper()
	status, got, _ := s.readRange(t, "")
	return status, got
}

// readRange asks the route for the metrics with that query, and also
// returns the answer as it came.
func (s *metricsSetup) readRange(t *testing.T, query string) (int, metricsJSON, string) {
	t.Helper()
	a := api{readRoles: []string{"owner"}, lio: s.m.lio, poolID: testkit.Pool, nics: oneNIC, metrics: s.m}
	srv := httptest.NewServer(newServer("127.0.0.1:0", a, nil).Handler)
	defer srv.Close()
	status, body := do(t, srv, http.MethodGet, metricsRoute+query, "", testkit.User)
	var got metricsJSON
	if status == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("answer %q: %v", body, err)
		}
	}
	return status, got, body
}

// TestThroughputSamples checks the rate of each reading and their mean in
// a point: the first reading gives nothing, a new session and a counter
// that went down count for nothing, and a closed session is left out.
func TestThroughputSamples(t *testing.T) {
	s := newMetricsSetup(t)
	s.session(t, testkit.Host, "", "")
	s.step(t, sampleEvery)
	if got := s.m.history["1h"].Recent(s.at); len(got) != 0 {
		t.Fatalf("first reading: got %v, want no point", got)
	}
	s.session(t, testkit.Host, "1000", "500")
	s.step(t, sampleEvery) // session just opened: nothing to compare with
	s.session(t, testkit.Host, "6000", "1500")
	s.session(t, "iqn.2026-12.lan.example:other", "70000", "70000")
	s.step(t, sampleEvery)                    // 1000 B/s read, 200 B/s written
	s.session(t, testkit.Host, "100", "2500") // reconnected: the read counter restarted
	s.step(t, 10*time.Second)                 // 100 B/s written
	s.session(t, testkit.Host, "", "")
	s.step(t, sampleEvery)
	// The mean of the readings of :10, :15 and :25, then the point in progress.
	want := []throughput.Point{{At: "2026-12-24T12:00:00Z", ReadBytesPerSecond: 333, WriteBytesPerSecond: 100}, {At: "2026-12-24T12:00:30Z", ReadBytesPerSecond: 0, WriteBytesPerSecond: 0}}
	if got := s.m.history["1h"].Recent(s.at); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestThroughputRanges checks, for each range, the time one point covers,
// the number of points kept, and that a point older than the range is left out.
func TestThroughputRanges(t *testing.T) {
	for _, span := range throughput.Ranges {
		s := newMetricsSetup(t)
		start := s.at
		for filled := 0; filled < span.Points+5; filled++ {
			s.m.history.Add(start.Add(time.Duration(filled)*span.Bucket), 100, 50)
		}
		s.at = start.Add(time.Duration(span.Points+4) * span.Bucket)
		query := "?range=" + span.Name
		if span.Name == throughput.Ranges[0].Name {
			query = "" // the default range
		}
		status, got, _ := s.readRange(t, query)
		points := got.Throughput.Points
		if status != http.StatusOK || got.Throughput.Range != span.Name || got.Throughput.IntervalSeconds != int(span.Bucket/time.Second) {
			t.Fatalf("%s: got %d, range %q every %d s", span.Name, status, got.Throughput.Range, got.Throughput.IntervalSeconds)
		}
		if len(points) != span.Points || points[len(points)-1] != (throughput.Point{At: s.at.Format(time.RFC3339), ReadBytesPerSecond: 100, WriteBytesPerSecond: 50}) {
			t.Errorf("%s: got %d points ending with %v, want %d ending at %s", span.Name, len(points), points[len(points)-1], span.Points, s.at.Format(time.RFC3339))
		}
		// Half the range later, with no new reading, the older half is gone:
		// the finished points of the other half stay, with the one in progress.
		s.at = s.at.Add(time.Duration(span.Points/2) * span.Bucket)
		if _, got, _ := s.readRange(t, "?range="+span.Name); len(got.Throughput.Points) != span.Points/2+1 {
			t.Errorf("%s, half a range later: got %d points, want %d", span.Name, len(got.Throughput.Points), span.Points/2+1)
		}
	}
}

// TestThroughputRangeRefused checks that a range the service does not keep
// is refused.
func TestThroughputRangeRefused(t *testing.T) {
	s := newMetricsSetup(t)
	for _, query := range []string{"?range=1m", "?range=1H", "?range=1h%20", "?range=1h&range=1d"} {
		status, _, body := s.readRange(t, query)
		if query == "?range=1h&range=1d" {
			// The first value counts, as for every query of the API.
			if status != http.StatusOK {
				t.Errorf("%s: got %d, want 200", query, status)
			}
			continue
		}
		if status != http.StatusBadRequest || !strings.Contains(body, `"code":"ErrBadRequest"`) || !strings.Contains(body, "range must be 1h, 1d or 1w") {
			t.Errorf("%s: got %d %s", query, status, body)
		}
	}
}

// TestThroughputHistoryKept checks that the history is written when a
// ten-minute point is finished, for the service only and with no draft
// left, and that a service that starts again finds it.
func TestThroughputHistoryKept(t *testing.T) {
	s := newMetricsSetup(t)
	dir := t.TempDir()
	s.m.historyFile = filepath.Join(dir, "throughput.json")
	s.session(t, testkit.Host, "0", "0")
	s.step(t, sampleEvery)
	s.session(t, testkit.Host, "5000", "2500")
	s.step(t, sampleEvery)
	if _, err := os.Stat(s.m.historyFile); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("before a ten-minute point is finished: got %v, want no file", err)
	}
	s.step(t, 10*time.Minute)
	info, err := os.Stat(s.m.historyFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("history file: got %v, %v, want mode 0600", info, err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("got %d files next to the history, want the history alone", len(left))
	}
	kept, err := throughput.Load(s.m.historyFile, s.at)
	if err != nil {
		t.Fatal(err)
	}
	for _, span := range throughput.Ranges {
		want := []throughput.Point{}
		if span.Name != "1w" { // the hour of the week is still in progress
			want = append(want, throughput.Point{At: "2026-12-24T12:00:00Z", ReadBytesPerSecond: 1000, WriteBytesPerSecond: 500})
		}
		if got := kept[span.Name].Recent(s.at); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v, want %v", span.Name, got, want)
		}
	}
	// The real clock is later than the points: the service keeps them.
	if m := newMetrics(s.m.lio, s.m.historyFile); len(m.history["1d"].Points) != 1 {
		t.Errorf("a service that starts: got %v", m.history["1d"].Points)
	}
}

// TestThroughputHistoryRefused checks the files the service does not take
// its history from, and that it then starts with an empty one.
func TestThroughputHistoryRefused(t *testing.T) {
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
	testkit.Put(t, path, cases["not JSON"])
	if m := newMetrics(lio.Reader{}, path); len(m.history) != len(throughput.Ranges) || len(m.history["1h"].Points) != 0 {
		t.Errorf("a service that starts on a refused file: got %v", m.history)
	}
	if _, err := throughput.Load(filepath.Dir(path), testkit.FixedNow()); err == nil {
		t.Error("a directory in place of the file: want an error")
	}
	if m := newMetrics(lio.Reader{}, filepath.Join(filepath.Dir(path), "none.json")); len(m.history["1h"].Points) != 0 {
		t.Errorf("a service that starts without a file: got %v", m.history)
	}
	if m := newMetrics(lio.Reader{}, ""); m.save() != nil || len(m.history) != len(throughput.Ranges) {
		t.Error("a service without a history file: want an empty history and nothing written")
	}
}

// TestThroughputHistoryNotWritten checks that a history that cannot be
// written is an error of the reading, and leaves no draft behind.
func TestThroughputHistoryNotWritten(t *testing.T) {
	s := newMetricsSetup(t)
	dir := t.TempDir()
	s.m.historyFile = filepath.Join(dir, "missing", "throughput.json")
	s.step(t, sampleEvery)
	s.step(t, sampleEvery)
	s.at = s.at.Add(10 * time.Minute)
	if err := s.m.sample(); err == nil || !strings.Contains(err.Error(), "write the throughput history") {
		t.Errorf("no directory: got %v", err)
	}
	// A directory that holds something cannot be replaced by the history.
	taken := filepath.Join(dir, "taken")
	testkit.Put(t, filepath.Join(taken, "kept"), "")
	if err := throughput.Save(taken, throughput.NewHistory().Stored()); err == nil {
		t.Error("a directory in place of the file: want an error")
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("got %d entries, want the directory alone and no draft", len(left))
	}
}

// TestSessionCounterFailures checks the counters the reader refuses, and
// those of a session that closes while it is read.
func TestSessionCounterFailures(t *testing.T) {
	s := newMetricsSetup(t)
	stats := filepath.Join(s.root, "iscsi", testkit.Target, lio.PortalGroup, "acls", testkit.Host, lio.SessionStats)
	s.session(t, testkit.Host, "12", "many")
	if err := s.m.sample(); err == nil || !strings.Contains(err.Error(), "not a number of bytes") {
		t.Errorf("malformed counter: got %v", err)
	}
	s.session(t, testkit.Host, "12", "")
	if found, err := s.m.lio.SessionCounters(); err != nil || len(found) != 0 {
		t.Errorf("session closed between the reads: got %v, %v", found, err)
	}
	// A directory in place of a counter cannot be read.
	if err := os.Remove(filepath.Join(stats, "rxdata_octs")); err != nil {
		t.Fatal(err)
	}
	if found, err := s.m.lio.SessionCounters(); err != nil || len(found) != 0 {
		t.Errorf("host removed between the reads: got %v, %v", found, err)
	}
	if err := os.Mkdir(filepath.Join(stats, "rxdata_octs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.lio.SessionCounters(); err == nil || !strings.Contains(err.Error(), "read the session counter") {
		t.Errorf("unreadable counter: got %v", err)
	}
	if _, err := (lio.Reader{Root: "["}).SessionCounters(); err == nil {
		t.Error("malformed root: no error")
	}
}

// TestMetricsCountHostsOnce checks that a host of two host groups counts
// once, connected as soon as one of its sessions is open.
func TestMetricsCountHostsOnce(t *testing.T) {
	s := newMetricsSetup(t)
	second := filepath.Join(s.root, "iscsi", "iqn.2026-12.lan.unas:db", lio.PortalGroup)
	testkit.Put(t, filepath.Join(second, "enable"), "1")
	testkit.Put(t, filepath.Join(second, "param", "TargetAlias"), "DB hosts")
	for _, dir := range []string{"np", "lun"} {
		if err := os.MkdirAll(filepath.Join(second, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	testkit.Put(t, filepath.Join(second, "acls", testkit.Host, "tag"), "linux")
	testkit.Put(t, filepath.Join(second, "acls", "iqn.2026-12.lan.example:idle", "tag"), "linux")
	testkit.Put(t, filepath.Join(second, "attrib", "authentication"), "0")
	testkit.Put(t, filepath.Join(second, "auth", "userid"), lio.UnsetAuth)
	testkit.Put(t, filepath.Join(second, "acls", testkit.Host, "info"), "InitiatorName: "+testkit.Host)
	testkit.Put(t, filepath.Join(second, "acls", "iqn.2026-12.lan.example:idle", "info"), lio.NoSessionPrefix)
	status, got := s.read(t)
	if status != http.StatusOK || got.Hosts != (hostsJSON{Connected: 1, Expected: 2}) {
		t.Errorf("got %d %+v, want 1 host connected of 2", status, got.Hosts)
	}
}

// TestMetricsSpace checks the space answered before and after a measure: an
// extent counts for the snapshots of a LUN only when nothing else holds it.
func TestMetricsSpace(t *testing.T) {
	s := newMetricsSetup(t)
	_, got := s.read(t)
	space := got.Space
	if space.SnapshotBytes != nil || space.SnapshotsMeasuredAt != "" || len(space.LUNs) != 1 || space.LUNs[0].SnapshotBytes != nil {
		t.Fatalf("before any measure: got %+v", space)
	}
	if space.LUNBytes != testkit.ImageSize || *space.VolumeBytes != 1000 || *space.FreeBytes != 400 || space.LUNs[0].ID != testkit.Serial {
		t.Errorf("sizes: got %+v", space)
	}
	places := map[string][]storage.Extent{
		"vm1.img":                             {{Start: 1000, Size: 100, Used: 60}},
		"other.img":                           {{Start: 3000, Size: 30, Used: 30}},
		".snapshots/vm1/a.img":                {{Start: 1000, Size: 100, Used: 100}, {Start: 2000, Size: 70, Used: 70}, {Start: 3000, Size: 30, Used: 30}, {Start: 4000, Size: 5, Used: 5}},
		".snapshots/vm1/b.img":                {{Start: 2000, Size: 70, Used: 10}, {Start: 5000, Size: 8, Used: 8}},
		".snapshots/db9/20261224T100000Z.img": {{Start: 4000, Size: 5, Used: 5}, {Start: 6000, Size: 900, Used: 900}},
	}
	for name := range places {
		testkit.Put(t, filepath.Join(s.dir, name), "data")
	}
	testkit.Put(t, filepath.Join(s.dir, ".snapshots", "vm1", "gone.img"), "data")
	s.m.extents = func(_ context.Context, path string) ([]storage.Extent, error) {
		rel, err := filepath.Rel(s.dir, path)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(rel, "gone.img") {
			return nil, os.ErrNotExist
		}
		return places[rel], nil
	}
	if err := s.m.measureSpace(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, got = s.read(t)
	space = got.Space
	if space.SnapshotBytes == nil || *space.SnapshotBytes != 78 || *space.LUNs[0].SnapshotBytes != 78 {
		t.Errorf("after the measure: got %+v, want 78 bytes (70 and 8)", space)
	}
	if space.SnapshotsMeasuredAt != "2026-12-24T12:00:00Z" || space.SnapshotsError != "" {
		t.Errorf("measure time: got %q, error %q", space.SnapshotsMeasuredAt, space.SnapshotsError)
	}
}

// TestMetricsSpaceFailures checks that a failed measure keeps the last
// figures and tells why, and that a volume that cannot be read is an error.
func TestMetricsSpaceFailures(t *testing.T) {
	s := newMetricsSetup(t)
	if err := s.m.measureSpace(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.m.extents = func(context.Context, string) ([]storage.Extent, error) { return nil, errors.New("no btrfs here") }
	if err := s.m.measureSpace(context.Background()); err == nil {
		t.Fatal("failing extents: no error")
	}
	_, got := s.read(t)
	if got.Space.SnapshotsError != "no btrfs here" || got.Space.SnapshotBytes == nil {
		t.Errorf("failed measure: got %+v", got.Space)
	}
	s.m.extents = func(context.Context, string) ([]storage.Extent, error) {
		return make([]storage.Extent, maxMeasuredExtents+1), nil
	}
	if err := s.m.measureSpace(context.Background()); err == nil || !strings.Contains(err.Error(), "too many extents") {
		t.Errorf("too many extents: got %v", err)
	}
	// A file in place of the snapshot directories cannot be listed.
	testkit.Put(t, filepath.Join(s.dir, snapshotDir), "x")
	if err := s.m.measureSpace(context.Background()); err == nil {
		t.Error("unreadable snapshot directory: no error")
	}
	s.m.volume = storage.VolumeSpace
	if _, _, err := storage.VolumeSpace(filepath.Join(s.dir, "missing")); err == nil {
		t.Error("missing directory: no error")
	}
	if status, _ := s.read(t); status != http.StatusOK {
		t.Errorf("real volume: got %d", status)
	}
	s.m.volume = func(string) (uint64, uint64, error) { return 0, 0, errors.New("gone") }
	if status, _ := s.read(t); status != http.StatusInternalServerError {
		t.Errorf("volume not read: got %d, want 500", status)
	}
}

// TestMetricsWithoutLIO checks the answers when configfs cannot be read,
// and that the route asks for a user.
func TestMetricsWithoutLIO(t *testing.T) {
	s := newMetricsSetup(t)
	a := api{readRoles: []string{"owner"}, lio: s.m.lio, poolID: testkit.Pool, nics: oneNIC, metrics: s.m}
	srv := httptest.NewServer(newServer("127.0.0.1:0", a, nil).Handler)
	defer srv.Close()
	if status, _ := do(t, srv, http.MethodGet, metricsRoute, "", ""); status != http.StatusForbidden {
		t.Errorf("no user: got %d, want 403", status)
	}
	// A file in place of the storage objects stops the space, then the measure.
	core := filepath.Join(s.root, "core", "fileio_0", "vm1", "udev_path")
	if err := os.Remove(core); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(core, 0o755); err != nil {
		t.Fatal(err)
	}
	if status, _ := s.read(t); status != http.StatusInternalServerError {
		t.Errorf("backstores not read: got %d, want 500", status)
	}
	if err := s.m.measureSpace(context.Background()); err == nil {
		t.Error("backstores not read: the measure gave no error")
	}
	s.m.lio = lio.Reader{Root: filepath.Join(s.root, "core", "fileio_0", "hba_info")}
	if status, _ := s.read(t); status != http.StatusInternalServerError {
		t.Errorf("targets not read: got %d, want 500", status)
	}
}

// TestMetricsRunStops checks that the two loops work at once, log a failure
// that repeats without stopping, and end when their context does.
func TestMetricsRunStops(t *testing.T) {
	s := newMetricsSetup(t)
	s.m.historyFile = filepath.Join(t.TempDir(), "throughput.json")
	s.session(t, testkit.Host, "bad", "bad")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.m.run(ctx, time.Millisecond, time.Millisecond)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for measured := false; !measured; {
		if time.Now().After(deadline) {
			t.Fatal("no measure in 10 s")
		}
		time.Sleep(5 * time.Millisecond)
		s.m.mu.Lock()
		measured = !s.m.measuredAt.IsZero()
		s.m.mu.Unlock()
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the loops did not stop after cancel")
	}
	if _, err := throughput.Load(s.m.historyFile, time.Now()); err != nil {
		t.Errorf("history written when the loops stop: %v", err)
	}
	// A history that cannot be written does not keep the loops from ending.
	s.m.historyFile = filepath.Join(t.TempDir(), "missing", "throughput.json")
	stopped, stop := context.WithCancel(context.Background())
	stop()
	s.m.run(stopped, time.Hour, time.Hour)
}
