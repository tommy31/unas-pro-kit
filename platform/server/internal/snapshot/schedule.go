package snapshot

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	// schedulesFile cannot be the name of a LUN, which never starts with a dot.
	schedulesFile    = ".schedules.json"
	maxKeptSnapshots = 100
	// ScheduleTick is how often the service looks for a snapshot to take.
	ScheduleTick = 30 * time.Second
)

// defaultSchedule is what the panel proposes for a LUN that has no schedule.
var defaultSchedule = Schedule{Frequency: "daily", Hour: 2, Keep: 7}

// Schedule says when the snapshots of one LUN are taken, on the clock of the
// NAS, and how many of them are kept.
type Schedule struct {
	Frequency string `json:"frequency"` // hourly, daily or weekly
	Weekday   int    `json:"weekday"`   // 0 is Sunday; weekly only
	Hour      int    `json:"hour"`      // daily and weekly only
	Minute    int    `json:"minute"`
	Keep      int    `json:"keep"`
}

// plan is the schedule of one LUN as it is stored. Since is when it was set:
// an instant the schedule names before that asks for no snapshot.
type plan struct {
	Schedule
	Since time.Time `json:"since"`
}

// ScheduleSetting is the schedule of one LUN as the panel reads and writes it.
type ScheduleSetting struct {
	Enabled bool `json:"enabled"`
	Schedule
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
func (s Schedule) Check() error {
	switch {
	case s.Frequency != "hourly" && s.Frequency != "daily" && s.Frequency != "weekly":
		return web.BadRequest("frequency must be hourly, daily or weekly")
	case s.Weekday < 0 || s.Weekday > 6:
		return web.BadRequest("weekday must be 0 (Sunday) to 6 (Saturday)")
	case s.Hour < 0 || s.Hour > 23:
		return web.BadRequest("hour must be 0 to 23")
	case s.Minute < 0 || s.Minute > 59:
		return web.BadRequest("minute must be 0 to 59")
	case s.Keep < 1 || s.Keep > maxKeptSnapshots:
		return web.BadRequest("snapshots to keep must be 1 to %d", maxKeptSnapshots)
	}
	return nil
}

// previous returns the last instant, now included, at which the schedule
// asked for a snapshot, on the clock of now.
func (s Schedule) Previous(now time.Time) time.Time {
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
func (s Schedule) Next(now time.Time) time.Time {
	slot := s.Previous(now)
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
	return filepath.Join(dir, Dir, schedulesFile)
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
	if err := storage.ReplaceFile(path, raw); err != nil {
		return fmt.Errorf("write the snapshot schedules: %w", err)
	}
	return nil
}

// scheduleAnswer describes the schedule of one LUN for the panel. Without a
// Schedule, it carries the values the panel proposes.
func (s *Service) scheduleAnswer(id string, plans map[string]plan) ScheduleSetting {
	p, planned := plans[id]
	if !planned {
		return ScheduleSetting{Schedule: defaultSchedule}
	}
	next := p.Next(s.Now())
	return ScheduleSetting{Enabled: true, Schedule: p.Schedule, Next: &next, LastError: s.attempts[id].err}
}

// ScheduleOf returns the schedule of a LUN, or the one the panel proposes.
func (s *Service) ScheduleOf(id string) (ScheduleSetting, error) {
	b, err := s.LUN(id)
	if err != nil {
		return ScheduleSetting{}, err
	}
	plans, err := loadSchedules(s.Dir)
	if err != nil {
		return ScheduleSetting{}, err
	}
	return s.scheduleAnswer(b.Serial, plans), nil
}

// SetSchedule sets the schedule of a LUN, or removes it. The snapshots
// already taken stay.
func (s *Service) SetSchedule(id string, in ScheduleSetting) (ScheduleSetting, error) {
	if _, err := s.LUN(id); err != nil {
		return ScheduleSetting{}, err
	}
	if in.Enabled {
		if err := in.Schedule.Check(); err != nil {
			return ScheduleSetting{}, err
		}
	}
	plans, err := s.currentPlans()
	if err != nil {
		return ScheduleSetting{}, err
	}
	delete(plans, id)
	if in.Enabled {
		plans[id] = plan{Schedule: in.Schedule, Since: s.Now()}
	}
	if err := saveSchedules(s.Dir, plans); err != nil {
		return ScheduleSetting{}, err
	}
	delete(s.attempts, id)
	return s.scheduleAnswer(id, plans), nil
}

// DropSchedule forgets the snapshot schedule of a LUN that is deleted. A LUN
// without a schedule changes nothing.
func (s *Service) DropSchedule(id string) error {
	plans, err := loadSchedules(s.Dir)
	if err != nil {
		return err
	}
	if _, planned := plans[id]; !planned {
		return nil
	}
	delete(plans, id)
	delete(s.attempts, id)
	return saveSchedules(s.Dir, plans)
}

// currentPlans reads the schedules, without those of LUNs that no longer exist.
func (s *Service) currentPlans() (map[string]plan, error) {
	plans, err := loadSchedules(s.Dir)
	if err != nil {
		return nil, err
	}
	stores, err := s.LIO.Backstores()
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

// TakeDue takes the snapshot of every LUN whose schedule named an instant
// since it was set. An instant missed while the service was stopped is caught
// up once, whatever the number of instants missed.
func (s *Service) TakeDue() error {
	s.LIO.Lock()
	defer s.LIO.Unlock()
	s.Space.Watch()
	plans, err := loadSchedules(s.Dir)
	if err != nil || len(plans) == 0 {
		return err
	}
	stores, err := s.LIO.Backstores()
	if err != nil {
		return err
	}
	if s.attempts == nil {
		s.attempts = map[string]attempt{}
	}
	now := s.Now()
	for _, b := range stores {
		p, planned := plans[b.Serial]
		if !planned || filepath.Dir(b.File) != filepath.Clean(s.Dir) {
			continue
		}
		slot := p.Previous(now)
		if !slot.After(p.Since) || s.attempts[b.Serial].slot.Equal(slot) {
			continue
		}
		s.attempts[b.Serial] = attempt{slot: slot}
		if err := s.followPlan(b, p, slot); err != nil {
			slog.Error("scheduled snapshot failed", "lun", b.Name, "err", err)
			s.attempts[b.Serial] = attempt{slot: slot, err: err.Error()}
			s.Notify.Raise(unifi.SnapshotFailed, fmt.Sprintf("The scheduled snapshot of %s was not taken: %v", b.Name, err))
		}
	}
	return nil
}

// followPlan takes the snapshot an instant of the schedule asks for, unless
// one was taken since, then deletes the scheduled snapshots beyond those to
// keep. A snapshot taken by hand is never deleted.
func (s *Service) followPlan(b lio.Backstore, p plan, slot time.Time) error {
	all, err := ListOf(b)
	if err != nil {
		return err
	}
	scheduled := []Snapshot{}
	for _, snap := range all {
		if snap.Scheduled {
			scheduled = append(scheduled, snap)
		}
	}
	if last := len(scheduled) - 1; last >= 0 && !slot.After(scheduled[last].CreatedAt) {
		return nil
	}
	taken, err := s.take(b, true)
	if err != nil {
		return err
	}
	slog.Info("scheduled snapshot taken", "snapshot", taken.ID, "lun", b.Name)
	scheduled = append(scheduled, taken)
	for _, old := range scheduled[:max(0, len(scheduled)-p.Keep)] {
		if err := os.Remove(filepath.Join(DirOf(b), old.ID+".img")); err != nil {
			return fmt.Errorf("delete scheduled snapshot %s of %s: %w", old.ID, b.Name, err)
		}
		slog.Info("scheduled snapshot deleted by the retention", "snapshot", old.ID, "lun", b.Name, "kept", p.Keep)
	}
	return nil
}
