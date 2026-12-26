package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	scheduleRoute = apiPrefix + "ext/luns/{id}/snapshot-schedule"
	// schedulesFile cannot be the name of a LUN, which never starts with a dot.
	schedulesFile = ".schedules.json"
	// scheduledSuffix ends the identifier of a snapshot taken by a schedule:
	// only those are deleted to make room for newer ones.
	scheduledSuffix  = "-auto"
	beforeStopSuffix = "-stop"
	maxKeptSnapshots = 100
	// scheduleTick is how often the service looks for a snapshot to take.
	scheduleTick = 30 * time.Second
)

// defaultSchedule is what the panel proposes for a LUN that has no schedule.
var defaultSchedule = schedule{Frequency: "daily", Hour: 2, Keep: 7}

// schedule says when the snapshots of one LUN are taken, on the clock of the
// NAS, and how many of them are kept.
type schedule struct {
	Frequency string `json:"frequency"` // hourly, daily or weekly
	Weekday   int    `json:"weekday"`   // 0 is Sunday; weekly only
	Hour      int    `json:"hour"`      // daily and weekly only
	Minute    int    `json:"minute"`
	Keep      int    `json:"keep"`
}

// plan is the schedule of one LUN as it is stored. Since is when it was set:
// an instant the schedule names before that asks for no snapshot.
type plan struct {
	schedule
	Since time.Time `json:"since"`
}

// scheduleJSON is the schedule of one LUN as the panel reads and writes it.
type scheduleJSON struct {
	Enabled bool `json:"enabled"`
	schedule
	Next      *time.Time `json:"next,omitempty"`
	LastError string     `json:"lastError"`
}

// attempt is the last scheduled snapshot tried for one LUN. There is one try
// per instant of the schedule: a failure is reported once, not at every tick.
type attempt struct {
	slot time.Time
	err  string
}

// check refuses a schedule the service could not follow.
func (s schedule) check() error {
	switch {
	case s.Frequency != "hourly" && s.Frequency != "daily" && s.Frequency != "weekly":
		return badRequest("frequency must be hourly, daily or weekly")
	case s.Weekday < 0 || s.Weekday > 6:
		return badRequest("weekday must be 0 (Sunday) to 6 (Saturday)")
	case s.Hour < 0 || s.Hour > 23:
		return badRequest("hour must be 0 to 23")
	case s.Minute < 0 || s.Minute > 59:
		return badRequest("minute must be 0 to 59")
	case s.Keep < 1 || s.Keep > maxKeptSnapshots:
		return badRequest("snapshots to keep must be 1 to %d", maxKeptSnapshots)
	}
	return nil
}

// previous returns the last instant, now included, at which the schedule
// asked for a snapshot, on the clock of now.
func (s schedule) previous(now time.Time) time.Time {
	year, month, day := now.Date()
	if s.Frequency == "hourly" {
		slot := time.Date(year, month, day, now.Hour(), s.Minute, 0, 0, now.Location())
		if slot.After(now) {
			slot = slot.Add(-time.Hour)
		}
		return slot
	}
	slot := time.Date(year, month, day, s.Hour, s.Minute, 0, 0, now.Location())
	for slot.After(now) || (s.Frequency == "weekly" && int(slot.Weekday()) != s.Weekday) {
		day--
		slot = time.Date(year, month, day, s.Hour, s.Minute, 0, 0, now.Location())
	}
	return slot
}

// next returns the first instant after now at which the schedule asks for a snapshot.
func (s schedule) next(now time.Time) time.Time {
	slot := s.previous(now)
	switch s.Frequency {
	case "hourly":
		return slot.Add(time.Hour)
	case "weekly":
		return slot.AddDate(0, 0, 7)
	}
	return slot.AddDate(0, 0, 1)
}

// schedulesPath returns the file that holds the schedules of the LUNs kept in dir.
func schedulesPath(dir string) string {
	return filepath.Join(dir, snapshotDir, schedulesFile)
}

// loadSchedules reads the schedules of the LUNs kept in dir, by LUN
// identifier. Without a file, no LUN has a schedule.
func loadSchedules(dir string) (map[string]plan, error) {
	plans := map[string]plan{}
	raw, err := os.ReadFile(schedulesPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return plans, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the snapshot schedules: %w", err)
	}
	if err := json.Unmarshal(raw, &plans); err != nil {
		return nil, fmt.Errorf("snapshot schedules in %s: %w", schedulesPath(dir), err)
	}
	return plans, nil
}

// saveSchedules replaces the schedule file in one step: a crash leaves the
// old file or the new one, never half of one.
func saveSchedules(dir string, plans map[string]plan) error {
	path := schedulesPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("snapshot directory: %w", err)
	}
	raw, err := json.MarshalIndent(plans, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the snapshot schedules: %w", err)
	}
	if err := os.WriteFile(path+".new", raw, 0o600); err != nil {
		return fmt.Errorf("write the snapshot schedules: %w", err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		return fmt.Errorf("replace the snapshot schedules: %w", err)
	}
	return nil
}

// scheduleAnswer describes the schedule of one LUN for the panel. Without a
// schedule, it carries the values the panel proposes.
func (wr *writer) scheduleAnswer(id string, plans map[string]plan) scheduleJSON {
	p, planned := plans[id]
	if !planned {
		return scheduleJSON{schedule: defaultSchedule}
	}
	next := p.next(wr.now())
	return scheduleJSON{Enabled: true, schedule: p.schedule, Next: &next, LastError: wr.attempts[id].err}
}

// getSchedule answers GET /ext/luns/{id}/snapshot-schedule.
func (wr *writer) getSchedule(w http.ResponseWriter, req *http.Request) {
	wr.mu.Lock()
	defer wr.mu.Unlock()
	b, err := wr.lunInDir(req.PathValue("id"))
	if err != nil {
		respondError(w, req, err)
		return
	}
	plans, err := loadSchedules(wr.lunDir)
	if err != nil {
		respondError(w, req, err)
		return
	}
	writeJSON(w, http.StatusOK, wr.scheduleAnswer(b.Serial, plans))
}

// setSchedule answers PATCH /ext/luns/{id}/snapshot-schedule: it sets the
// schedule of a LUN, or removes it. The snapshots already taken stay.
func (wr *writer) setSchedule(_ context.Context, id string, body json.RawMessage) (any, error) {
	var in scheduleJSON
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, badRequest("body: %v", err)
	}
	if _, err := wr.lunInDir(id); err != nil {
		return nil, err
	}
	if in.Enabled {
		if err := in.schedule.check(); err != nil {
			return nil, err
		}
	}
	plans, err := wr.currentPlans()
	if err != nil {
		return nil, err
	}
	delete(plans, id)
	if in.Enabled {
		plans[id] = plan{schedule: in.schedule, Since: wr.now()}
	}
	if err := saveSchedules(wr.lunDir, plans); err != nil {
		return nil, err
	}
	delete(wr.attempts, id)
	return wr.scheduleAnswer(id, plans), nil
}

// dropSchedule forgets the snapshot schedule of a LUN that is deleted. A LUN
// without a schedule changes nothing.
func (wr *writer) dropSchedule(id string) error {
	plans, err := loadSchedules(wr.lunDir)
	if err != nil {
		return err
	}
	if _, planned := plans[id]; !planned {
		return nil
	}
	delete(plans, id)
	delete(wr.attempts, id)
	return saveSchedules(wr.lunDir, plans)
}

// currentPlans reads the schedules, without those of LUNs that no longer exist.
func (wr *writer) currentPlans() (map[string]plan, error) {
	plans, err := loadSchedules(wr.lunDir)
	if err != nil {
		return nil, err
	}
	stores, err := wr.read.lio.backstores()
	if err != nil {
		return nil, err
	}
	current := map[string]plan{}
	for _, b := range stores {
		if p, planned := plans[b.Serial]; planned {
			current[b.Serial] = p
		}
	}
	return current, nil
}

// runSchedules takes the scheduled snapshots until ctx is cancelled. A
// failure that repeats is logged once.
func (wr *writer) runSchedules(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	logged := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		failure := ""
		if err := wr.takeDue(); err != nil {
			failure = err.Error()
		}
		if failure != "" && failure != logged {
			log.Printf("ERROR scheduled snapshots: %s", failure)
		}
		logged = failure
	}
}

// takeDue takes the snapshot of every LUN whose schedule named an instant
// since it was set. An instant missed while the service was stopped is caught
// up once, whatever the number of instants missed.
func (wr *writer) takeDue() error {
	wr.mu.Lock()
	defer wr.mu.Unlock()
	wr.watchSpace()
	plans, err := loadSchedules(wr.lunDir)
	if err != nil || len(plans) == 0 {
		return err
	}
	stores, err := wr.read.lio.backstores()
	if err != nil {
		return err
	}
	if wr.attempts == nil {
		wr.attempts = map[string]attempt{}
	}
	now := wr.now()
	for _, b := range stores {
		p, planned := plans[b.Serial]
		if !planned || filepath.Dir(b.File) != filepath.Clean(wr.lunDir) {
			continue
		}
		slot := p.previous(now)
		if !slot.After(p.Since) || wr.attempts[b.Serial].slot.Equal(slot) {
			continue
		}
		wr.attempts[b.Serial] = attempt{slot: slot}
		if err := wr.followPlan(b, p, slot); err != nil {
			log.Printf("ERROR scheduled snapshot of %s: %v", b.Name, err)
			wr.attempts[b.Serial] = attempt{slot: slot, err: err.Error()}
			wr.alarms.raise(alarmSnapshotFailed, fmt.Sprintf("The scheduled snapshot of %s was not taken: %v", b.Name, err))
		}
	}
	return nil
}

// followPlan takes the snapshot an instant of the schedule asks for, unless
// one was taken since, then deletes the scheduled snapshots beyond those to
// keep. A snapshot taken by hand is never deleted.
func (wr *writer) followPlan(b backstore, p plan, slot time.Time) error {
	all, err := listSnapshots(b)
	if err != nil {
		return err
	}
	scheduled := []snapshotJSON{}
	for _, snap := range all {
		if snap.Scheduled {
			scheduled = append(scheduled, snap)
		}
	}
	if last := len(scheduled) - 1; last >= 0 && !slot.After(scheduled[last].CreatedAt) {
		return nil
	}
	taken, err := wr.snapshot(b, true)
	if err != nil {
		return err
	}
	log.Printf("INFO scheduled snapshot %s of %s taken", taken.ID, b.Name)
	scheduled = append(scheduled, taken)
	for _, old := range scheduled[:max(0, len(scheduled)-p.Keep)] {
		if err := os.Remove(filepath.Join(snapshotsOf(b), old.ID+".img")); err != nil {
			return fmt.Errorf("delete scheduled snapshot %s of %s: %w", old.ID, b.Name, err)
		}
		log.Printf("INFO scheduled snapshot %s of %s deleted: the last %d are kept", old.ID, b.Name, p.Keep)
	}
	return nil
}
