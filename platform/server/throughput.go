package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
	"unas-kitd/internal/storage"
	"unas-kitd/internal/web"
)

// historyVersion is the format of the file that keeps the throughput.
const historyVersion = 1

// throughputRange is one view of the throughput: its name in the API, the
// time one point covers, and the number of points it keeps.
type throughputRange struct {
	name   string
	bucket time.Duration
	points int
}

// throughputRanges are the views the dashboard of Drive offers: the last
// hour, the last day and the last week. The first one is the default.
var throughputRanges = []throughputRange{
	{name: "1h", bucket: 30 * time.Second, points: 120},
	{name: "1d", bucket: 10 * time.Minute, points: 144},
	{name: "1w", bucket: time.Hour, points: 168},
}

// saveRange names the view whose points decide when the history is written:
// once for each of its points, so once every ten minutes.
const saveRange = "1d"

// rangeNamed returns the view of that name. An empty name is the default.
func rangeNamed(name string) (throughputRange, error) {
	if name == "" {
		return throughputRanges[0], nil
	}
	for _, span := range throughputRanges {
		if span.name == name {
			return span, nil
		}
	}
	return throughputRange{}, web.BadRequest("range must be 1h, 1d or 1w")
}

// series is the throughput of one view: its finished points, oldest first,
// and the sums of the samples of the point in progress.
type series struct {
	span    throughputRange
	points  []throughputPointJSON
	start   time.Time
	read    float64
	write   float64
	samples int
}

// average returns the point in progress: the mean of its samples so far.
func (s *series) average() throughputPointJSON {
	return throughputPointJSON{
		At:                  s.start.UTC().Format(time.RFC3339),
		ReadBytesPerSecond:  uint64(s.read / float64(s.samples)),
		WriteBytesPerSecond: uint64(s.write / float64(s.samples)),
	}
}

// add counts one sample, in bytes per second. It tells whether the sample
// finished the point that was in progress.
func (s *series) add(at time.Time, read, write float64) bool {
	start := at.UTC().Truncate(s.span.bucket)
	finished := s.samples > 0 && !start.Equal(s.start)
	if finished {
		s.points = append(s.points, s.average())
		if extra := len(s.points) - s.span.points; extra > 0 {
			s.points = append([]throughputPointJSON{}, s.points[extra:]...)
		}
		s.read, s.write, s.samples = 0, 0, 0
	}
	s.start = start
	s.read += read
	s.write += write
	s.samples++
	return finished
}

// recent returns the points the view shows at that time, oldest first: the
// finished ones that are not older than the view, then the one in progress.
func (s *series) recent(now time.Time) []throughputPointJSON {
	oldest := now.Add(-time.Duration(s.span.points) * s.span.bucket).UTC().Format(time.RFC3339)
	shown := []throughputPointJSON{}
	for _, point := range s.points {
		// Both are RFC 3339 times in UTC: they sort as text.
		if point.At >= oldest {
			shown = append(shown, point)
		}
	}
	if s.samples > 0 {
		shown = append(shown, s.average())
	}
	if extra := len(shown) - s.span.points; extra > 0 {
		shown = shown[extra:]
	}
	return shown
}

// history is the throughput of every view.
type history map[string]*series

// newHistory returns an empty history.
func newHistory() history {
	h := history{}
	for _, span := range throughputRanges {
		h[span.name] = &series{span: span}
	}
	return h
}

// add counts one sample in every view. It tells whether the history is
// worth writing: a point of the view named by saveRange is finished.
func (h history) add(at time.Time, read, write float64) bool {
	due := false
	for name, s := range h {
		if s.add(at, read, write) && name == saveRange {
			due = true
		}
	}
	return due
}

// historyFile is what the file of the history holds: the finished points
// of every view. The points in progress are not kept: a restart loses them.
type historyFile struct {
	Version int                              `json:"version"`
	Series  map[string][]throughputPointJSON `json:"series"`
}

// stored returns the finished points of every view, to write them.
func (h history) stored() historyFile {
	file := historyFile{Version: historyVersion, Series: map[string][]throughputPointJSON{}}
	for name, s := range h {
		file.Series[name] = append([]throughputPointJSON{}, s.points...)
	}
	return file
}

// checkPoints refuses the points of a file that this service cannot have
// written for that view: too many, out of order, off the grid of the view,
// or later than now.
func checkPoints(span throughputRange, points []throughputPointJSON, now time.Time) error {
	if len(points) > span.points {
		return fmt.Errorf("range %s has %d points, at most %d", span.name, len(points), span.points)
	}
	var before time.Time
	for rank, point := range points {
		at, err := time.Parse(time.RFC3339, point.At)
		if err != nil {
			return fmt.Errorf("range %s, point %d: %w", span.name, rank, err)
		}
		if at.After(now) || !at.Equal(at.Truncate(span.bucket)) || (rank > 0 && !at.After(before)) {
			return fmt.Errorf("range %s, point %d: unexpected time %s", span.name, rank, point.At)
		}
		before = at
	}
	return nil
}

// parseHistory reads the history a file holds and checks it.
func parseHistory(raw []byte, now time.Time) (history, error) {
	var file historyFile
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return nil, err
	}
	if file.Version != historyVersion {
		return nil, fmt.Errorf("version %d, expected %d", file.Version, historyVersion)
	}
	h := newHistory()
	for name, points := range file.Series {
		s, known := h[name]
		if !known {
			return nil, fmt.Errorf("unknown range %q", name)
		}
		if err := checkPoints(s.span, points, now); err != nil {
			return nil, err
		}
		s.points = points
	}
	return h, nil
}

// loadHistory reads the history kept in path. A file that does not exist
// yet is an empty history: the service has not written one.
func loadHistory(path string, now time.Time) (history, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newHistory(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the throughput history: %w", err)
	}
	h, err := parseHistory(raw, now)
	if err != nil {
		return nil, fmt.Errorf("read the throughput history %s: %w", path, err)
	}
	return h, nil
}

// saveHistory writes the history to path, readable by the service only. It
// writes a file next to path and renames it, so that a reader never finds a
// half-written history.
func saveHistory(path string, file historyFile) error {
	raw, err := json.Marshal(file)
	if err != nil {
		return fmt.Errorf("write the throughput history: %w", err)
	}
	if err := storage.ReplaceFile(path, raw); err != nil {
		return fmt.Errorf("write the throughput history: %w", err)
	}
	return nil
}

// throughputPointJSON is the mean iSCSI throughput of all the hosts over the
// time one point of its range covers, which starts at At.
type throughputPointJSON struct {
	At                  string `json:"at"`
	ReadBytesPerSecond  uint64 `json:"readBytesPerSecond"`
	WriteBytesPerSecond uint64 `json:"writeBytesPerSecond"`
}
