// Package update installs a published release of the kit on the NAS, when
// the Updates page asks for it. The service that the page calls only leaves
// a request; a unit of its own runs the update, and trusts nothing of that
// request: the release must be newer than the one installed, its sums signed
// by the key of the releases, and its archive the one the sums name. A
// release that does not install, or that breaks the kit, is taken back.
// The same unit goes back to the release before, when the page asks: that
// release is downloaded and verified as an update is.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/release"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
)

const (
	// RequestFile is where the service leaves the release to install, and
	// what starts the unit of the update.
	RequestFile = "/run/unas-kitd/update-request"
	// StateFile is where the update tells how far it is.
	StateFile = "/run/unas-kit-update.state"
	// Timeout is how long an update may take.
	Timeout = 10 * time.Minute
	// rollbackTimeout is how long putting the release before back may take.
	rollbackTimeout = 5 * time.Minute
	// stagingDir and previousDir are, in the directory of the kit, where a
	// release is unpacked and where the files it replaces are kept.
	stagingDir  = "staging"
	previousDir = "previous"
)

// The states of an update.
const (
	Running = "running"
	Done    = "done"
	Failed  = "failed"
)

// State is how far an update is, as the Updates page reads it.
type State struct {
	Version string    `json:"version"`
	State   string    `json:"state"`
	Step    string    `json:"step,omitempty"`
	Error   string    `json:"error,omitempty"`
	At      time.Time `json:"at"`
	// Revert tells a way back to the release before, not an update.
	Revert bool `json:"revert,omitempty"`
}

// Updater installs a release in the directory of the kit.
type Updater struct {
	// Installed is the release that runs.
	Installed string
	// Dir is the directory of the kit.
	Dir string
	// Source is the HTTPS address the files of the releases are under.
	Source string
	Client *http.Client
	// ArchiveLimit is the size the archive of a release may not exceed.
	ArchiveLimit int64
	// Install installs the files of the directory of the kit in the system.
	Install func(ctx context.Context) error
	// Healthy fails when the kit is broken.
	Healthy func(ctx context.Context) error
	// StateFile is where the update tells how far it is.
	StateFile string
	Now       func() time.Time
	// reverting tells that the request is a way back.
	reverting bool
}

// OfNAS returns the update of the kit of a NAS: it reads the published
// releases, installs with install.sh and checks with the health check of
// the binary in place.
func OfNAS(dir, installed string) *Updater {
	return &Updater{
		Installed: installed, Dir: dir, Source: Source, ArchiveLimit: maxArchiveBytes,
		Client:    &http.Client{CheckRedirect: httpsOnly},
		StateFile: StateFile, Now: time.Now,
		Install: func(ctx context.Context) error {
			return run(ctx, "/bin/bash", filepath.Join(dir, "install.sh"))
		},
		Healthy: func(ctx context.Context) error {
			return run(ctx, filepath.Join(dir, "ui", "unas-kitd"), "-check", "-kit-dir", dir)
		},
	}
}

// run runs a command of the kit, whose output goes to the journal.
func run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	return cmd.Run()
}

// TakeRequest returns the release a request asks for, and removes the
// request: it is answered once.
func TakeRequest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the request: %w", err)
	}
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("remove the request: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// Run answers a request and tells how it ended: it installs the release the
// request names, or goes back to the release before.
func (u *Updater) Run(ctx context.Context, asked string) error {
	version, err := u.target(asked)
	if err != nil {
		u.tell(State{State: Failed, Error: err.Error()})
		return err
	}
	slog.Info("update asked", "installed", u.Installed, "version", version, "revert", u.reverting)
	if err := u.update(ctx, version); err != nil {
		u.tell(State{Version: version, State: Failed, Error: err.Error()})
		return err
	}
	u.tell(State{Version: version, State: Done})
	slog.Info("update installed", "version", version)
	return nil
}

// update downloads a release next to the kit, then installs it. What was
// downloaded is removed whatever happens.
func (u *Updater) update(ctx context.Context, version string) error {
	if !u.reverting && !release.Newer(version, u.Installed) {
		return fmt.Errorf("the release %s is not newer than the one installed, %s", version, u.Installed)
	}
	staging := filepath.Join(u.Dir, stagingDir)
	if err := emptyDir(staging); err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("the downloaded release was not removed", "err", err)
		}
	}()
	u.tell(State{Version: version, State: Running, Step: "download"})
	packed, err := u.verified(ctx, version, staging)
	if err != nil {
		return err
	}
	u.tell(State{Version: version, State: Running, Step: "unpack"})
	files := filepath.Join(staging, "files")
	if err := unpacked(packed, files, version); err != nil {
		return err
	}
	names, err := listed(files)
	if err != nil {
		return err
	}
	gone, err := leaving(u.Dir, names)
	if err != nil {
		return err
	}
	return u.install(ctx, version, payload{files: files, gone: gone})
}

// payload is an unpacked release ready to install: where its files are, and
// the files of the kit installed that it no longer lists.
type payload struct {
	files string
	gone  []string
}

// emptyDir makes dir new and private, without what an update before left.
func emptyDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("prepare %s: %w", dir, err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("prepare %s: %w", dir, err)
	}
	return nil
}

// verified downloads the archive of a release in staging and returns its
// path, once the signature of its sums and its own sum are checked.
func (u *Updater) verified(ctx context.Context, version, staging string) (string, error) {
	key, err := loadKey(filepath.Join(u.Dir, KeyFile))
	if err != nil {
		return "", err
	}
	sums, err := u.small(ctx, version, "SHA256SUMS")
	if err != nil {
		return "", err
	}
	signature, err := u.small(ctx, version, "SHA256SUMS.sig")
	if err != nil {
		return "", err
	}
	sum, err := archiveSum(key, sums, signature, version)
	if err != nil {
		return "", err
	}
	packed := filepath.Join(staging, archiveName(version))
	if err := u.archive(ctx, version, packed, sum); err != nil {
		return "", err
	}
	return packed, nil
}

// unpacked unpacks a verified archive under files, and refuses one that
// does not tell the release it was asked for.
func unpacked(packed, files, version string) error {
	archive, err := os.Open(packed)
	if err != nil {
		return fmt.Errorf("read the archive: %w", err)
	}
	defer archive.Close()
	if err := unpack(archive, files); err != nil {
		return err
	}
	told, err := os.ReadFile(filepath.Join(files, VersionFile))
	if err != nil {
		return fmt.Errorf("the archive does not tell its release: %w", err)
	}
	if strings.TrimSpace(string(told)) != version {
		return fmt.Errorf("the archive holds the release %.32q, not %s", strings.TrimSpace(string(told)), version)
	}
	return nil
}

// install puts the files of a release in place and installs them. A release
// that does not install, or that breaks a kit that was not broken, is taken
// back, and the release before it stays the one the kit can go back to.
func (u *Updater) install(ctx context.Context, version string, next payload) (err error) {
	previous := filepath.Join(u.Dir, previousDir)
	record := filepath.Join(previous, VersionFile)
	before, err := os.ReadFile(record)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the release before: %w", err)
	}
	defer func() {
		if err != nil && before != nil {
			keepBefore(record, before)
		}
	}()
	if err := emptyDir(previous); err != nil {
		return err
	}
	brokenBefore := u.Healthy(ctx) != nil
	u.tell(State{Version: version, State: Running, Step: "install"})
	placed := &swap{dir: u.Dir, previous: previous}
	if err := placed.keep(next.gone); err != nil {
		return err
	}
	if err := placed.apply(next.files); err != nil {
		return u.takeBack(ctx, version, placed, err)
	}
	if err := u.Install(ctx); err != nil {
		return u.takeBack(ctx, version, placed, fmt.Errorf("install the release %s: %w", version, err))
	}
	u.tell(State{Version: version, State: Running, Step: "check"})
	if err := u.Healthy(ctx); err != nil && !brokenBefore {
		return u.takeBack(ctx, version, placed, fmt.Errorf("the kit is broken with the release %s: %w", version, err))
	}
	return nil
}

// takeBack puts the release before back in place and installs it again,
// even when the update ran out of time. It returns why the update failed,
// and how far the way back went.
func (u *Updater) takeBack(ctx context.Context, version string, placed *swap, cause error) error {
	slog.Error("update failed, the release before is put back", "version", version, "err", cause)
	u.tell(State{Version: version, State: Running, Step: "rollback"})
	if err := placed.undo(); err != nil {
		return fmt.Errorf("%w; the files before could not all be put back (%w): copy the kit again with deploy.sh", cause, err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	if err := u.Install(ctx); err != nil {
		return fmt.Errorf("%w; the files of %s are back, but install.sh failed (%w): run it again", cause, u.Installed, err)
	}
	return fmt.Errorf("%w; the release %s is back in place", cause, u.Installed)
}

// tell writes how far the update is. A state that cannot be written is
// logged: the update goes on.
func (u *Updater) tell(state State) {
	state.At, state.Revert = u.Now().UTC(), u.reverting
	slog.Info("update", "version", state.Version, "state", state.State, "step", state.Step)
	data, err := json.Marshal(state)
	if err == nil {
		err = storage.ReplaceFile(u.StateFile, data)
	}
	if err != nil {
		slog.Warn("the state of the update was not written", "err", err)
	}
}
