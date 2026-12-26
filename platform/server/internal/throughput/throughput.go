// Package throughput keeps the iSCSI throughput of the last week, as
// series of points of several precisions, across a restart of the service.
package throughput

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// historyVersion is the format of the file that keeps the throughput.
const historyVersion = 1

// throughputRange is one view of the throughput: its name in the API, the
// time one point covers, and the number of points it keeps.
type throughputRange struct {
	Name   string
	Bucket time.Duration
	Points int
}

// Ranges are the views the dashboard of Drive offers: the last
// hour, the last day and the last week. The first one is the default.
var Ranges = []throughputRange{
	{Name: "1h", Bucket: 30 * time.Second, Points: 120},
	{Name: "1d", Bucket: 10 * time.Minute, Points: 144},
	{Name: "1w", Bucket: time.Hour, Points: 168},
}

// saveRange names the view whose points decide when the history is written:
// once for each of its points, so once every ten minutes.
const saveRange = "1d"

// RangeNamed returns the view of that name. An empty name is the default.
func RangeNamed(name string) (throughputRange, error) {
	if name == "" {
		return Ranges[0], nil
	}
	for _, span := range Ranges {
		if span.Name == name {
			return span, nil
		}
	}
	return throughputRange{}, web.BadRequest("range must be 1h, 1d or 1w")
}

// series is the throughput of one view: its finished points, oldest first,
// and the sums of the samples of the point in progress.
type series struct {
	span    throughputRange
	Points  []Point
	start   time.Time
	read    float64
	write   float64
	samples int
}

// average returns the point in progress: the mean of its samples so far.
func (s *series) average() Point {
	return Point{
		At:                  s.start.UTC().Format(time.RFC3339),
		ReadBytesPerSecond:  uint64(s.read / float64(s.samples)),
		WriteBytesPerSecond: uint64(s.write / float64(s.samples)),
	}
}

// Add counts one sample, in bytes per second. It tells whether the sample
// finished the point that was in progress.
func (s *series) add(at time.Time, read, write float64) bool {
	start := at.UTC().Truncate(s.span.Bucket)
	finished := s.samples > 0 && !start.Equal(s.start)
	if finished {
		s.Points = append(s.Points, s.average())
		if extra := len(s.Points) - s.span.Points; extra > 0 {
			s.Points = append([]Point{}, s.Points[extra:]...)
		}
		s.read, s.write, s.samples = 0, 0, 0
	}
	s.start = start
	s.read += read
	s.write += write
	s.samples++
	return finished
}

// Recent returns the points the view shows at that time, oldest first: the
// finished ones that are not older than the view, then the one in progress.
func (s *series) Recent(now time.Time) []Point {
	oldest := now.Add(-time.Duration(s.span.Points) * s.span.Bucket).UTC().Format(time.RFC3339)
	shown := []Point{}
	for _, point := range s.Points {
		// Both are RFC 3339 times in UTC: they sort as text.
		if point.At >= oldest {
			shown = append(shown, point)
		}
	}
	if s.samples > 0 {
		shown = append(shown, s.average())
	}
	if extra := len(shown) - s.span.Points; extra > 0 {
		shown = shown[extra:]
	}
	return shown
}

// History is the throughput of every view.
type History map[string]*series

// NewHistory returns an empty history.
func NewHistory() History {
	h := History{}
	for _, span := range Ranges {
		h[span.Name] = &series{span: span}
	}
	return h
}

// Add counts one sample in every view. It tells whether the history is
// worth writing: a point of the view named by saveRange is finished.
func (h History) Add(at time.Time, read, write float64) bool {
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
	Version int                `json:"version"`
	Series  map[string][]Point `json:"series"`
}

// Stored returns the finished points of every view, to write them.
func (h History) Stored() historyFile {
	file := historyFile{Version: historyVersion, Series: map[string][]Point{}}
	for name, s := range h {
		file.Series[name] = append([]Point{}, s.Points...)
	}
	return file
}

// checkPoints refuses the points of a file that this service cannot have
// written for that view: too many, out of order, off the grid of the view,
// or later than now.
func checkPoints(span throughputRange, points []Point, now time.Time) error {
	if len(points) > span.Points {
		return fmt.Errorf("range %s has %d points, at most %d", span.Name, len(points), span.Points)
	}
	var before time.Time
	for rank, point := range points {
		at, err := time.Parse(time.RFC3339, point.At)
		if err != nil {
			return fmt.Errorf("range %s, point %d: %w", span.Name, rank, err)
		}
		if at.After(now) || !at.Equal(at.Truncate(span.Bucket)) || (rank > 0 && !at.After(before)) {
			return fmt.Errorf("range %s, point %d: unexpected time %s", span.Name, rank, point.At)
		}
		before = at
	}
	return nil
}

// parseHistory reads the history a file holds and checks it.
func parseHistory(raw []byte, now time.Time) (History, error) {
	var file historyFile
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return nil, err
	}
	if file.Version != historyVersion {
		return nil, fmt.Errorf("version %d, expected %d", file.Version, historyVersion)
	}
	h := NewHistory()
	for name, points := range file.Series {
		s, known := h[name]
		if !known {
			return nil, fmt.Errorf("unknown range %q", name)
		}
		if err := checkPoints(s.span, points, now); err != nil {
			return nil, err
		}
		s.Points = points
	}
	return h, nil
}

// Load reads the history kept in path. A file that does not exist
// yet is an empty history: the service has not written one.
func Load(path string, now time.Time) (History, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return NewHistory(), nil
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

// Save writes the history to path, readable by the service only. It
// writes a file next to path and renames it, so that a reader never finds a
// half-written history.
func Save(path string, file historyFile) error {
	raw, err := json.Marshal(file)
	if err != nil {
		return fmt.Errorf("write the throughput history: %w", err)
	}
	if err := storage.ReplaceFile(path, raw); err != nil {
		return fmt.Errorf("write the throughput history: %w", err)
	}
	return nil
}

// Point is the mean iSCSI throughput of all the hosts over the
// time one point of its range covers, which starts at At.
type Point struct {
	At                  string `json:"at"`
	ReadBytesPerSecond  uint64 `json:"readBytesPerSecond"`
	WriteBytesPerSecond uint64 `json:"writeBytesPerSecond"`
}
