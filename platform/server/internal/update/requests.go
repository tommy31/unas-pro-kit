package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/release"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// stepAsked is the step of an update that is asked and not started yet.
const stepAsked = "asked"

// Requests is what the service of the pages does about an update: it
// leaves the request the unit of the update answers, and reads how far that
// unit is. It installs nothing.
type Requests struct {
	// Releases tells the release installed and the latest one published.
	Releases interface{ Status() release.Status }
	// RequestFile is where the request is left, StateFile where the update tells how far it is.
	RequestFile, StateFile string
	Now                    func() time.Time
	// Dir is the directory of the kit, where an update keeps the release
	// before. Without it the kit never goes back.
	Dir string
}

// RevertTo returns the release the kit can go back to, or nothing.
func (r *Requests) RevertTo() string {
	if r.Dir == "" {
		return ""
	}
	before, err := Before(r.Dir, r.Releases.Status().Installed)
	if err != nil {
		slog.Warn("the release before cannot be read", "err", err)
	}
	return before
}

// Revert leaves the request of a way back to the release before, which the
// page names to tell what its user saw. The request itself names no release.
func (r *Requests) Revert(version string) (State, error) {
	before := r.RevertTo()
	if before == "" || version != before {
		return State{}, web.Conflict("the kit cannot go back to the release %.32q", version)
	}
	if now := r.Current(); now.State == Running {
		return State{}, web.Conflict("the update to %s is in progress", now.Version)
	}
	if err := storage.ReplaceFile(r.RequestFile, []byte(RevertRequest+"\n")); err != nil {
		return State{}, fmt.Errorf("leave the request of the way back: %w", err)
	}
	return State{Version: before, State: Running, Step: stepAsked, At: r.Now().UTC(), Revert: true}, nil
}

// Ask leaves a request for a release. Only the latest release published is
// asked for, when it is newer than the one installed and no update runs.
func (r *Requests) Ask(version string) (State, error) {
	if !versionPattern.MatchString(version) {
		return State{}, web.BadRequest("version %.32q is not a release of the kit", version)
	}
	status := r.Releases.Status()
	if !status.UpdateAvailable || version != status.Latest {
		return State{}, web.Conflict("the release %s is not a newer release than the one installed, %s", version, status.Installed)
	}
	if now := r.Current(); now.State == Running {
		return State{}, web.Conflict("the update to %s is in progress", now.Version)
	}
	if err := storage.ReplaceFile(r.RequestFile, []byte(version+"\n")); err != nil {
		return State{}, fmt.Errorf("leave the request of the update: %w", err)
	}
	return State{Version: version, State: Running, Step: stepAsked, At: r.Now().UTC()}, nil
}

// Current returns how far the update is: asked, as the unit of the update
// last told, or nothing when no update was asked since the NAS started. An
// update that tells nothing for longer than it may take is no longer running.
func (r *Requests) Current() State {
	if asked, err := os.ReadFile(r.RequestFile); err == nil {
		version := strings.TrimSpace(string(asked))
		if version == RevertRequest {
			return State{Version: r.RevertTo(), State: Running, Step: stepAsked, At: r.Now().UTC(), Revert: true}
		}
		if !versionPattern.MatchString(version) {
			version = ""
		}
		return State{Version: version, State: Running, Step: stepAsked, At: r.Now().UTC()}
	}
	told, err := os.ReadFile(r.StateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return State{}
	}
	var state State
	if err == nil {
		err = json.Unmarshal(told, &state)
	}
	if err != nil {
		return State{State: Failed, Error: "the state of the update cannot be read: " + err.Error(), At: r.Now().UTC()}
	}
	if state.State == Running && r.Now().Sub(state.At) > Timeout+rollbackTimeout {
		state.State, state.Error = Failed, "the update stopped without telling why: see journalctl -u unas-kit-update"
	}
	return state
}
