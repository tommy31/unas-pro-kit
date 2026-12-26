// Package space keeps a reserve of free space on the volumes of the NAS:
// snapshots and backups stop before a volume fills up, because a full volume
// fails the hosts of its LUNs.
package space

import (
	"fmt"
	"log/slog"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// States of a volume against the reserve, as the pages read them.
const (
	OK      = "ok"
	Low     = "low"
	Blocked = "blocked"
)

// gigabyte is the unit of the sizes in a notification, in powers of ten as in the Drive UI.
const gigabyte = 1e9

// Reserve is the share of a volume, in percent, that snapshots and backups
// leave free. Under WarnPercent the pages warn; under BlockPercent new copies
// are refused. A BlockPercent of 0 refuses nothing.
type Reserve struct {
	WarnPercent  int
	BlockPercent int
}

// Usage is the free space of one volume and its state against the reserve.
type Usage struct {
	FreeBytes    int64  `json:"freeBytes"`
	TotalBytes   int64  `json:"totalBytes"`
	WarnPercent  int    `json:"warnPercent"`
	BlockPercent int    `json:"blockPercent"`
	State        string `json:"state"`
}

// Volume reads the space of the volume that holds a directory.
type Volume interface {
	// FreeBytes returns the space a write can still use in dir.
	FreeBytes(dir string) (int64, error)
	// TotalBytes returns the size of the volume that holds dir.
	TotalBytes(dir string) (int64, error)
}

// Notifier tells the owner of the NAS that a volume fills up.
type Notifier interface {
	// Raise sends the event of this id, with this text.
	Raise(id, body string)
}

// Service compares the free space of the volumes with the reserve.
type Service struct {
	Volume  Volume
	Reserve Reserve
	Notify  Notifier
	// LunDir is the directory of the LUN images, whose volume is watched.
	LunDir string
	// SharesDir is the directory of the shared drives, empty when no backup is written there.
	SharesDir string
	// last is the state of the LUN volume at the last look, to tell a change once.
	last string
}

// Of reads the free space of the volume of dir and compares it with the reserve.
func (s *Service) Of(dir string) (Usage, error) {
	free, err := s.Volume.FreeBytes(dir)
	if err != nil {
		return Usage{}, err
	}
	total, err := s.Volume.TotalBytes(dir)
	if err != nil {
		return Usage{}, err
	}
	u := Usage{FreeBytes: free, TotalBytes: total, WarnPercent: s.Reserve.WarnPercent, BlockPercent: s.Reserve.BlockPercent, State: OK}
	switch {
	case free*100 < total*int64(s.Reserve.BlockPercent):
		u.State = Blocked
	case free*100 < total*int64(s.Reserve.WarnPercent):
		u.State = Low
	}
	return u, nil
}

// Check refuses a new copy on the volume of dir while its free space is
// under the blocking threshold.
func (s *Service) Check(dir string) error {
	u, err := s.Of(dir)
	if err != nil {
		return err
	}
	if u.State == Blocked {
		return web.Conflict("not enough free space on the volume: %d of %d bytes are free, and snapshots and backups stop under %d%%. Delete snapshots, copies or files first", u.FreeBytes, u.TotalBytes, u.BlockPercent)
	}
	return nil
}

// Watch raises an alarm when the volume of the LUNs goes under a threshold
// of the reserve: once per change, not at every look.
func (s *Service) Watch() {
	u, err := s.Of(s.LunDir)
	if err != nil {
		slog.Error("free space of the LUN volume unreadable", "err", err)
		return
	}
	rank := map[string]int{OK: 0, Low: 1, Blocked: 2}
	worse := rank[u.State] > rank[s.last]
	s.last = u.State
	if !worse {
		return
	}
	free := fmt.Sprintf("%.1f GB free of %.1f GB", float64(u.FreeBytes)/gigabyte, float64(u.TotalBytes)/gigabyte)
	if u.State == Blocked {
		s.Notify.Raise(unifi.VolumeFull, fmt.Sprintf("%s: snapshots and backups are refused under %d%% free.", free, u.BlockPercent))
		return
	}
	s.Notify.Raise(unifi.VolumeLow, fmt.Sprintf("%s: snapshots and backups stop under %d%% free.", free, u.BlockPercent))
}
