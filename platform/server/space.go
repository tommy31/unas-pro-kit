package main

import (
	"fmt"
	"net/http"
)

const spaceRoute = apiPrefix + "ext/space"

// States of a volume against the reserve, as the pages read them.
const (
	spaceOK      = "ok"
	spaceLow     = "low"
	spaceBlocked = "blocked"
)

// spaceReserve is the share of a volume, in percent, that snapshots and
// backups leave free. Under warnPercent the pages warn; under blockPercent
// new copies are refused, because a volume that fills up fails the hosts of
// its LUNs. A blockPercent of 0 refuses nothing.
type spaceReserve struct {
	warnPercent  int
	blockPercent int
}

// validate refuses thresholds that cannot be told apart or respected.
func (r spaceReserve) validate() error {
	if r.blockPercent < 0 || r.warnPercent > 90 || r.blockPercent > r.warnPercent {
		return fmt.Errorf("-space-block-percent %d and -space-warn-percent %d: want 0 <= block <= warn <= 90", r.blockPercent, r.warnPercent)
	}
	return nil
}

// reserveJSON is the free space of one volume and its state against the reserve.
type reserveJSON struct {
	FreeBytes    int64  `json:"freeBytes"`
	TotalBytes   int64  `json:"totalBytes"`
	WarnPercent  int    `json:"warnPercent"`
	BlockPercent int    `json:"blockPercent"`
	State        string `json:"state"`
}

// space reads the free space of the volume of dir and compares it with the
// reserve.
func (wr *writer) space(dir string) (reserveJSON, error) {
	free, err := wr.free(dir)
	if err != nil {
		return reserveJSON{}, err
	}
	total, err := wr.capacity(dir)
	if err != nil {
		return reserveJSON{}, err
	}
	s := reserveJSON{FreeBytes: free, TotalBytes: total, WarnPercent: wr.reserve.warnPercent, BlockPercent: wr.reserve.blockPercent, State: spaceOK}
	switch {
	case free*100 < total*int64(wr.reserve.blockPercent):
		s.State = spaceBlocked
	case free*100 < total*int64(wr.reserve.warnPercent):
		s.State = spaceLow
	}
	return s, nil
}

// checkReserve refuses a new copy on the volume of dir while its free space
// is under the blocking threshold.
func (wr *writer) checkReserve(dir string) error {
	s, err := wr.space(dir)
	if err != nil {
		return err
	}
	if s.State == spaceBlocked {
		return conflict("not enough free space on the volume: %d of %d bytes are free, and snapshots and backups stop under %d%%. Delete snapshots, copies or files first", s.FreeBytes, s.TotalBytes, s.BlockPercent)
	}
	return nil
}

// getSpace answers GET /ext/space: the volume of the LUNs and, when backups
// are on, the one of the shared drives.
func (wr *writer) getSpace(w http.ResponseWriter, _ *http.Request) {
	luns, err := wr.space(wr.lunDir)
	if err != nil {
		internalError(w, "read the space of the LUN volume", err)
		return
	}
	answer := map[string]reserveJSON{"luns": luns}
	if wr.backups != nil {
		shared, err := wr.space(wr.backups.sharesDir)
		if err != nil {
			internalError(w, "read the space of the shared drives", err)
			return
		}
		answer["sharedDrives"] = shared
	}
	writeJSON(w, http.StatusOK, answer)
}

// totalBytes returns the size of the volume that holds dir.
func totalBytes(dir string) (int64, error) {
	total, _, err := volumeSpace(dir)
	if err != nil {
		return 0, fmt.Errorf("size of the volume of %s: %w", dir, err)
	}
	return int64(total), nil
}
