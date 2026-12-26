package iscsi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/throughput"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	metricsRoute = web.APIPrefix + "ext/metrics"
	// sampleEvery is the time between two readings of the throughput.
	sampleEvery = 5 * time.Second
	// spaceEvery is the time between two measures of the snapshot space,
	// which reads every extent of every image.
	spaceEvery = 5 * time.Minute
)

// throughputJSON is the iSCSI throughput over one range, oldest point first.
type throughputJSON struct {
	Range           string             `json:"range"`
	IntervalSeconds int                `json:"intervalSeconds"`
	Points          []throughput.Point `json:"points"`
}

// hostsJSON counts the hosts allowed in a host group, and those of them
// that have a session open.
type hostsJSON struct {
	Connected int `json:"connected"`
	Expected  int `json:"expected"`
}

// lunSpaceJSON is the space of one LUN. SnapshotBytes is what deleting its
// snapshots would free; it is absent while the snapshots are not measured.
type lunSpaceJSON struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	SizeBytes     int64   `json:"sizeBytes"`
	UsedBytes     int64   `json:"usedBytes"`
	SnapshotBytes *uint64 `json:"snapshotBytes,omitempty"`
}

// spaceJSON is the space of the LUNs and of their snapshots on their volume.
// The snapshot figures are measured from time to time: SnapshotsMeasuredAt
// tells when, and SnapshotsError why the last measure failed. The figures of
// the volume are absent when there is no LUN.
type spaceJSON struct {
	LUNBytes            int64          `json:"lunBytes"`
	LUNUsedBytes        int64          `json:"lunUsedBytes"`
	SnapshotBytes       *uint64        `json:"snapshotBytes,omitempty"`
	SnapshotsMeasuredAt string         `json:"snapshotsMeasuredAt,omitempty"`
	SnapshotsError      string         `json:"snapshotsError,omitempty"`
	VolumeBytes         *uint64        `json:"volumeBytes,omitempty"`
	FreeBytes           *uint64        `json:"freeBytes,omitempty"`
	LUNs                []lunSpaceJSON `json:"luns"`
}

// metricsJSON is what the dashboard of Drive shows about iSCSI.
type metricsJSON struct {
	Hosts      hostsJSON      `json:"hosts"`
	Throughput throughputJSON `json:"throughput"`
	Space      spaceJSON      `json:"space"`
}

// metrics keeps what the dashboard cannot read at each request: the
// throughput of the last week, sampled from the session counters, and the
// snapshot space. historyFile is where the throughput is kept across a
// restart; without it the throughput is kept in memory only.
type metrics struct {
	lio         lio.Reader
	extents     func(ctx context.Context, path string) ([]storage.Extent, error)
	volume      func(dir string) (total, free uint64, err error)
	now         func() time.Time
	historyFile string

	mu         sync.Mutex
	last       map[string]lio.Counters
	lastAt     time.Time
	history    throughput.History
	snapshots  map[string]uint64 // by LUN serial
	measuredAt time.Time
	spaceError string
}

// grown returns how much a counter grew. A counter that went down belongs
// to a new session: its step counts for nothing.
func grown(before, after uint64) uint64 {
	if after < before {
		return 0
	}
	return after - before
}

// newMetrics returns the metrics of the LUNs that lio reads. The throughput
// kept in historyFile is loaded. A history that cannot be read is logged
// and left aside, and the service starts with an empty one: a week of
// throughput figures is not worth keeping the iSCSI API down.
func newMetrics(lio lio.Reader, historyFile string) *metrics {
	m := &metrics{lio: lio, extents: storage.FileExtents, volume: storage.VolumeSpace, now: time.Now, historyFile: historyFile, history: throughput.NewHistory()}
	if historyFile == "" {
		return m
	}
	kept, err := throughput.Load(historyFile, m.now())
	if err != nil {
		slog.Error("throughput history refused: it starts from nothing", "err", err)
		return m
	}
	m.history = kept
	return m
}

// count reads the session counters and adds what they grew by to every
// range of the throughput. The first reading only gives the counters the
// next one is compared with. It tells whether the history is worth writing.
func (m *metrics) count() (bool, error) {
	found, err := m.lio.SessionCounters()
	if err != nil {
		return false, err
	}
	at := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	due := false
	if elapsed := at.Sub(m.lastAt).Seconds(); !m.lastAt.IsZero() && elapsed > 0 {
		var read, write uint64
		for host, after := range found {
			if before, known := m.last[host]; known {
				read += grown(before.Read, after.Read)
				write += grown(before.Write, after.Write)
			}
		}
		due = m.history.Add(at, float64(read)/elapsed, float64(write)/elapsed)
	}
	m.last, m.lastAt = found, at
	return due, nil
}

// save writes the throughput to the history file, when there is one.
func (m *metrics) save() error {
	if m.historyFile == "" {
		return nil
	}
	m.mu.Lock()
	file := m.history.Stored()
	m.mu.Unlock()
	return throughput.Save(m.historyFile, file)
}

// sample adds one reading to the throughput, and writes the history each
// time a ten-minute point is finished.
func (m *metrics) sample() error {
	due, err := m.count()
	if err != nil || !due {
		return err
	}
	return m.save()
}

// snapshotSpace measures what the snapshots of each LUN take, by LUN serial.
// Every image and every snapshot next to the LUNs is read once.
func (m *metrics) snapshotSpace(ctx context.Context) (map[string]uint64, error) {
	stores, err := m.lio.Backstores()
	if err != nil {
		return nil, fmt.Errorf("read backstores: %w", err)
	}
	group := map[string]int{}
	dirs := []string{}
	for i, b := range stores {
		group[snapshot.DirOf(b)] = i
		if dir := filepath.Dir(b.File); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	held := []storage.Holding{}
	for _, dir := range dirs {
		files, err := snapshot.ImageFiles(dir)
		if err != nil {
			return nil, err
		}
		for _, path := range files {
			found, err := m.extents(ctx, path)
			if errors.Is(err, os.ErrNotExist) {
				continue // deleted since it was listed
			}
			if err != nil {
				return nil, err
			}
			if len(held)+len(found) > snapshot.MaxMeasuredExtents {
				return nil, errors.New("the images are in too many extents to be measured")
			}
			of, snapshot := group[filepath.Dir(path)]
			if !snapshot {
				of = -1
			}
			for _, e := range found {
				held = append(held, storage.Holding{Start: e.Start, Size: e.Size, Snapshot: of})
			}
		}
	}
	space := map[string]uint64{}
	for i, bytes := range storage.MeasureGroups(held, len(stores)) {
		space[stores[i].Serial] = bytes
	}
	return space, nil
}

// measureSpace measures the snapshot space within snapshot.UsageTimeout and keeps
// the result, or the reason of the failure next to the last result.
func (m *metrics) measureSpace(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, snapshot.UsageTimeout)
	defer cancel()
	space, err := m.snapshotSpace(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.spaceError = err.Error()
		return err
	}
	m.snapshots, m.measuredAt, m.spaceError = space, m.now(), ""
	return nil
}

// run samples the throughput and measures the snapshot space until ctx is
// cancelled, then writes the throughput history a last time. The two do not
// wait for each other: a measure can take long.
func (m *metrics) run(ctx context.Context, samples, measures time.Duration) {
	var running sync.WaitGroup
	running.Add(2)
	go func() {
		defer running.Done()
		every(ctx, samples, "sample the iSCSI throughput", m.sample)
	}()
	go func() {
		defer running.Done()
		every(ctx, measures, "measure the snapshots of the LUNs", func() error { return m.measureSpace(ctx) })
	}()
	running.Wait()
	if err := m.save(); err != nil {
		slog.Error("throughput history not written", "err", err)
	}
}

// hosts counts the hosts of the host groups, each one once.
func (m *metrics) hosts() (hostsJSON, error) {
	targets, err := m.lio.Targets()
	if err != nil {
		return hostsJSON{}, err
	}
	expected, connected := map[string]bool{}, map[string]bool{}
	for _, t := range targets {
		for _, host := range t.Initiators {
			expected[host.IQN] = true
			if host.Active {
				connected[host.IQN] = true
			}
		}
	}
	return hostsJSON{Connected: len(connected), Expected: len(expected)}, nil
}

// space reads the size of the LUNs and of their volume, and joins the last
// measure of their snapshots.
func (m *metrics) space() (spaceJSON, error) {
	stores, err := m.lio.Backstores()
	if err != nil {
		return spaceJSON{}, err
	}
	m.mu.Lock()
	snapshots, measuredAt, spaceError := m.snapshots, m.measuredAt, m.spaceError
	m.mu.Unlock()
	space := spaceJSON{SnapshotsError: spaceError, LUNs: []lunSpaceJSON{}}
	var total uint64
	for _, b := range stores {
		lun := lunSpaceJSON{ID: b.Serial, Name: b.Name, SizeBytes: b.SizeBytes, UsedBytes: b.UsedBytes}
		// A LUN created since the last measure has no figure yet.
		if bytes, measured := snapshots[b.Serial]; measured {
			lun.SnapshotBytes = &bytes
			total += bytes
		}
		space.LUNBytes += b.SizeBytes
		space.LUNUsedBytes += b.UsedBytes
		space.LUNs = append(space.LUNs, lun)
	}
	if !measuredAt.IsZero() {
		space.SnapshotBytes = &total
		space.SnapshotsMeasuredAt = measuredAt.UTC().Format(time.RFC3339)
	}
	if len(stores) > 0 {
		size, free, err := m.volume(filepath.Dir(stores[0].File))
		if err != nil {
			return spaceJSON{}, err
		}
		space.VolumeBytes, space.FreeBytes = &size, &free
	}
	return space, nil
}

// get answers GET /ext/metrics?range=1h|1d|1w. The range only chooses the
// throughput; without it the answer gives the last hour.
func (m *metrics) get(w http.ResponseWriter, req *http.Request) {
	span, err := throughput.RangeNamed(req.URL.Query().Get("range"))
	if err != nil {
		web.RespondError(w, req, err)
		return
	}
	hosts, err := m.hosts()
	if err != nil {
		web.InternalError(w, "read targets", err)
		return
	}
	space, err := m.space()
	if err != nil {
		web.InternalError(w, "read the space of the LUNs", err)
		return
	}
	m.mu.Lock()
	points := m.history[span.Name].Recent(m.now())
	m.mu.Unlock()
	web.WriteJSON(w, http.StatusOK, metricsJSON{
		Hosts:      hosts,
		Throughput: throughputJSON{Range: span.Name, IntervalSeconds: int(span.Bucket / time.Second), Points: points},
		Space:      space,
	})
}
