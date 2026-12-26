package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
	"unas-kitd/internal/web"
)

const (
	metricsRoute = web.APIPrefix + "ext/metrics"
	// sampleEvery is the time between two readings of the throughput.
	sampleEvery = 5 * time.Second
	// spaceEvery is the time between two measures of the snapshot space,
	// which reads every extent of every image.
	spaceEvery = 5 * time.Minute
)

// sessionStats is where LIO keeps the counters of the session of a host.
const sessionStats = "fabric_statistics/iscsi_sess_stats"

// counters are the bytes one iSCSI session has carried since it opened:
// read by the host, and written by it.
type counters struct{ read, write uint64 }

// throughputPointJSON is the mean iSCSI throughput of all the hosts over the
// time one point of its range covers, which starts at At.
type throughputPointJSON struct {
	At                  string `json:"at"`
	ReadBytesPerSecond  uint64 `json:"readBytesPerSecond"`
	WriteBytesPerSecond uint64 `json:"writeBytesPerSecond"`
}

// throughputJSON is the iSCSI throughput over one range, oldest point first.
type throughputJSON struct {
	Range           string                `json:"range"`
	IntervalSeconds int                   `json:"intervalSeconds"`
	Points          []throughputPointJSON `json:"points"`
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
	lio         lioReader
	extents     func(ctx context.Context, path string) ([]extent, error)
	volume      func(dir string) (total, free uint64, err error)
	now         func() time.Time
	historyFile string

	mu         sync.Mutex
	last       map[string]counters
	lastAt     time.Time
	history    history
	snapshots  map[string]uint64 // by LUN serial
	measuredAt time.Time
	spaceError string
}

// sessionCounters returns the counters of every open session, by the
// directory of its host on its target. A host without a session has empty
// counters and is left out.
func (l lioReader) sessionCounters() (map[string]counters, error) {
	sent, err := filepath.Glob(filepath.Join(l.root, "iscsi", "*", portalGroup, "acls", "*", sessionStats, "txdata_octs"))
	if err != nil {
		return nil, fmt.Errorf("list the session counters: %w", err)
	}
	found := map[string]counters{}
	for _, path := range sent {
		host := filepath.Dir(path)
		// The target sends what the host reads, and receives what it writes.
		read, open, err := readCounter(path)
		if err != nil {
			return nil, err
		}
		if !open {
			continue
		}
		write, open, err := readCounter(filepath.Join(host, "rxdata_octs"))
		if err != nil {
			return nil, err
		}
		if !open {
			continue // the session closed between the two reads
		}
		found[host] = counters{read: read, write: write}
	}
	return found, nil
}

// readCounter reads one session counter. It tells whether the session is
// open: LIO gives an empty counter for a host without a session.
func readCounter(path string) (value uint64, open bool, err error) {
	text, err := readTrimmed(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil // the host was removed since it was listed
	}
	if err != nil {
		return 0, false, fmt.Errorf("read the session counter: %w", err)
	}
	if text == "" {
		return 0, false, nil
	}
	value, err = strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("session counter %s holds %q, not a number of bytes", path, text)
	}
	return value, true, nil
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
func newMetrics(lio lioReader, historyFile string) *metrics {
	m := &metrics{lio: lio, extents: fileExtents, volume: volumeSpace, now: time.Now, historyFile: historyFile, history: newHistory()}
	if historyFile == "" {
		return m
	}
	kept, err := loadHistory(historyFile, m.now())
	if err != nil {
		log.Printf("ERROR %v: the throughput starts from nothing", err)
		return m
	}
	m.history = kept
	return m
}

// count reads the session counters and adds what they grew by to every
// range of the throughput. The first reading only gives the counters the
// next one is compared with. It tells whether the history is worth writing.
func (m *metrics) count() (bool, error) {
	found, err := m.lio.sessionCounters()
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
				read += grown(before.read, after.read)
				write += grown(before.write, after.write)
			}
		}
		due = m.history.add(at, float64(read)/elapsed, float64(write)/elapsed)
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
	file := m.history.stored()
	m.mu.Unlock()
	return saveHistory(m.historyFile, file)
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

// measureGroups returns, for each group of files, the size of the extents
// that only files of that group hold: what deleting the group would free.
// The snapshot field of a holding is the group of its file, or -1.
func measureGroups(held []holding, groups int) []uint64 {
	sort.Slice(held, func(i, j int) bool { return held[i].start < held[j].start })
	own := make([]uint64, groups)
	for i := 0; i < len(held); {
		first := held[i]
		alone := first.snapshot >= 0
		for i++; i < len(held) && held[i].start == first.start; i++ {
			alone = alone && held[i].snapshot == first.snapshot
		}
		if alone {
			own[first.snapshot] += first.size
		}
	}
	return own
}

// snapshotSpace measures what the snapshots of each LUN take, by LUN serial.
// Every image and every snapshot next to the LUNs is read once.
func (m *metrics) snapshotSpace(ctx context.Context) (map[string]uint64, error) {
	stores, err := m.lio.backstores()
	if err != nil {
		return nil, fmt.Errorf("read backstores: %w", err)
	}
	group := map[string]int{}
	dirs := []string{}
	for i, b := range stores {
		group[snapshotsOf(b)] = i
		if dir := filepath.Dir(b.File); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	held := []holding{}
	for _, dir := range dirs {
		files, err := imageFiles(dir)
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
			if len(held)+len(found) > maxMeasuredExtents {
				return nil, errors.New("the images are in too many extents to be measured")
			}
			of, snapshot := group[filepath.Dir(path)]
			if !snapshot {
				of = -1
			}
			for _, e := range found {
				held = append(held, holding{start: e.start, size: e.size, snapshot: of})
			}
		}
	}
	space := map[string]uint64{}
	for i, bytes := range measureGroups(held, len(stores)) {
		space[stores[i].Serial] = bytes
	}
	return space, nil
}

// measureSpace measures the snapshot space within usageTimeout and keeps
// the result, or the reason of the failure next to the last result.
func (m *metrics) measureSpace(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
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
		log.Printf("ERROR %v", err)
	}
}

// hosts counts the hosts of the host groups, each one once.
func (m *metrics) hosts() (hostsJSON, error) {
	targets, err := m.lio.targets()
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
	stores, err := m.lio.backstores()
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
	span, err := rangeNamed(req.URL.Query().Get("range"))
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
	points := m.history[span.name].recent(m.now())
	m.mu.Unlock()
	web.WriteJSON(w, http.StatusOK, metricsJSON{
		Hosts:      hosts,
		Throughput: throughputJSON{Range: span.name, IntervalSeconds: int(span.bucket / time.Second), Points: points},
		Space:      space,
	})
}
