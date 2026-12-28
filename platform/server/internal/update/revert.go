package update

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/release"
)

const (
	// RevertRequest is the request of a way back: it names no release. The
	// unit of the update finds itself the release the kit goes back to, in
	// a file the service of the pages cannot write.
	RevertRequest = "revert"
	// FirstRevertable is the oldest release a kit goes back to: the first
	// whose archive lists its files, which the update needs.
	FirstRevertable = "v0.3.3"
)

// Before returns the release the kit can go back to, or nothing: the one
// the last update replaced, when it is a published release older than the
// one installed. An update keeps the files it replaces, the one that names
// their release among them.
func Before(dir, installed string) (string, error) {
	told, err := os.ReadFile(filepath.Join(dir, previousDir, VersionFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the release before: %w", err)
	}
	before := strings.TrimSpace(string(told))
	if !versionPattern.MatchString(before) || !release.Newer(installed, before) || release.Newer(FirstRevertable, before) {
		return "", nil
	}
	return before, nil
}

// target returns the release a request asks for: the one it names, or the
// release before for a way back.
func (u *Updater) target(asked string) (string, error) {
	if asked != RevertRequest {
		if !versionPattern.MatchString(asked) {
			return "", fmt.Errorf("the request does not name a release: %.32q", asked)
		}
		return asked, nil
	}
	u.reverting = true
	before, err := Before(u.Dir, u.Installed)
	if err != nil {
		return "", err
	}
	if before == "" {
		return "", errors.New("the kit has no release to go back to")
	}
	return before, nil
}

// keepBefore writes back the name of the release before, which an update
// that failed has removed with the files it kept: the way back stays open.
func keepBefore(record string, name []byte) {
	err := os.MkdirAll(filepath.Dir(record), 0o700)
	if err == nil {
		err = os.WriteFile(record, name, 0o600)
	}
	if err != nil {
		slog.Warn("the release before is no longer named", "err", err)
	}
}
