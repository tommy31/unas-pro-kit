// Package health tells what an update of UniFi OS or of Drive broke in the
// kit: one check per part an update can remove or change.
package health

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	Route = web.DrivePrefix + "ext/health"

	OK      = "ok"
	Warning = "warning"
	Broken  = "broken"

	// Grace is the time the units of the kit get to settle after a
	// start, before what is still broken is told: the nginx rules are put
	// back after the service, and a boot takes over a minute.
	Grace = 3 * time.Minute
)

// Versions the kit was tried with: another one is told, not refused.
var (
	testedFirmware = []string{"6.0.20", "6.1.12", "6.2.6", "6.2.7"}
	testedDrive    = []string{"4.6.4", "4.7.13", "4.7.16"}

	firmwarePattern = regexp.MustCompile(`\.v(\d+\.\d+\.\d+)\.`)
	drivePattern    = regexp.MustCompile(`^swai-(\d+\.\d+\.\d+)\.js$`)
)

// healthCheck is one thing an update of UniFi OS or of Drive can break, with
// what to do when it is broken.
type healthCheck struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Detail string `json:"detail"`
	Remedy string `json:"remedy,omitempty"`
}

// Paths are the places of the NAS the checks read.
type Paths struct {
	Kernel    string // release of the running kernel
	Modules   string // LIO modules of the kit, one directory per kernel release
	Targetctl string // command of the package that restores the targets
	Saved     string // targets as LIO saves them
	SavedCopy string // their copy, which a firmware update keeps
	Nginx     string // state of the nginx rules of the kit
	Firmware  string // version of UniFi OS
	DriveUI   string // scripts of Drive, whose main one carries its version
	Seen      string // versions at the last start
}

// NASPaths returns the places of a real NAS, for a kit installed in dir.
func NASPaths(dir string) Paths {
	return Paths{
		Kernel: "/proc/sys/kernel/osrelease", Modules: filepath.Join(dir, "modules"), Targetctl: "/usr/bin/targetctl",
		Saved: "/etc/rtslib-fb-target/saveconfig.json", SavedCopy: filepath.Join(dir, "saveconfig.json"),
		Nginx: "/run/unas-kit-nginx.state", Firmware: "/usr/lib/version", DriveUI: "/usr/share/unifi-drive/ui",
		Seen: filepath.Join(dir, "state", "versions.json"),
	}
}

// Checker tells what works after a start: an update of UniFi OS keeps the
// units of the kit and removes the packages it added, and may change the
// Kernel its modules were built for.
type Checker struct {
	Paths    Paths
	Configfs string
	LunDir   string
	CheckDir func(dir string) error
	// Changed tells the versions that changed between the last start and this one.
	Changed []string
	// SystemLogs, when it is set, returns why the kit no longer writes to
	// the System Logs of Drive, or nil.
	SystemLogs func() error
}

// Report runs every check.
func (h Checker) Report() []healthCheck {
	checks := []healthCheck{h.modules(), h.lio(), h.tools(), h.volume(), h.Targets(), h.nginx(), h.Versions()}
	if h.SystemLogs != nil {
		checks = append(checks, h.systemLogs())
	}
	return checks
}

// systemLogs tells whether Drive still shows the iSCSI events as the kit
// writes them. The LUNs do not depend on it.
func (h Checker) systemLogs() healthCheck {
	if err := h.SystemLogs(); err != nil {
		return healthCheck{ID: "system-logs", State: Warning, Detail: err.Error(), Remedy: "Update the kit: this version of Drive changed its System Logs. Nothing else is affected."}
	}
	return healthCheck{ID: "system-logs", State: OK, Detail: "the changes of LUNs and host groups go to the System Logs of Drive"}
}

// Worst returns the state of a report: broken, warning or ok.
func Worst(checks []healthCheck) string {
	state := OK
	for _, c := range checks {
		if c.State == Broken {
			return Broken
		}
		if c.State == Warning {
			state = Warning
		}
	}
	return state
}

// Modules checks that the kit has LIO modules built for the running kernel.
func (h Checker) modules() healthCheck {
	c := healthCheck{ID: "kernel-modules", State: Broken, Remedy: "Build the modules for this kernel and copy them: steps 2, 3 and 6 of docs/installation.md."}
	release, err := os.ReadFile(h.Paths.Kernel)
	if err != nil {
		c.Detail = "the kernel release is not read: " + err.Error()
		return c
	}
	kernel := strings.TrimSpace(string(release))
	if _, err := os.Stat(filepath.Join(h.Paths.Modules, kernel, "target_core_mod.ko")); err != nil {
		c.Detail = "no LIO module for the kernel " + kernel + ": a firmware update changed it"
		return c
	}
	return healthCheck{ID: c.ID, State: OK, Detail: "built for the kernel " + kernel}
}

// lio checks that the kernel has its iSCSI target loaded.
func (h Checker) lio() healthCheck {
	if _, err := os.Stat(filepath.Join(h.Configfs, "core")); err != nil {
		return healthCheck{ID: "lio", State: Broken, Detail: "the iSCSI target of the kernel is not loaded", Remedy: "Run bash /persistent/unas-kit/load-modules.sh, then install.sh."}
	}
	return healthCheck{ID: "lio", State: OK, Detail: "loaded"}
}

// tools checks the package that restores the targets at boot: a firmware
// update removes it.
func (h Checker) tools() healthCheck {
	if _, err := os.Stat(h.Paths.Targetctl); err != nil {
		return healthCheck{ID: "lio-tools", State: Broken, Detail: "the package targetcli-fb is gone: a firmware update removes it, and no target is restored without it", Remedy: "Install it again and run install.sh: steps 7 and 9 of docs/installation.md."}
	}
	return healthCheck{ID: "lio-tools", State: OK, Detail: "installed"}
}

// volume checks the volume that holds the LUN images.
func (h Checker) volume() healthCheck {
	if err := h.CheckDir(h.LunDir); err != nil {
		return healthCheck{ID: "lun-volume", State: Broken, Detail: err.Error(), Remedy: "See Recovery in docs/installation.md: the images are on the pool, not lost."}
	}
	return healthCheck{ID: "lun-volume", State: OK, Detail: h.LunDir + " is mounted"}
}

// savedLUNs returns the image of every LUN of a saved configuration.
func savedLUNs(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var saved struct {
		Objects []struct {
			Plugin string `json:"plugin"`
			Dev    string `json:"dev"`
		} `json:"storage_objects"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	images := []string{}
	for _, o := range saved.Objects {
		if o.Plugin == "fileio" {
			images = append(images, o.Dev)
		}
	}
	return images, nil
}

// absent returns the names of the images that are not on the disk.
func absent(images []string) []string {
	missing := []string{}
	for _, image := range images {
		if _, err := os.Lstat(image); err != nil {
			missing = append(missing, filepath.Base(image))
		}
	}
	return missing
}

// MissingImages returns the LUN images a saved configuration names and the
// disk does not hold. A NAS with no configuration yet misses none.
func MissingImages(saved string) ([]string, error) {
	images, err := savedLUNs(saved)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return absent(images), nil
}

// Targets checks that every saved LUN has its image and is served, and that
// the copy a firmware update keeps is the configuration in use.
func (h Checker) Targets() healthCheck {
	c := healthCheck{ID: "targets", State: Broken, Remedy: "Run bash /persistent/unas-kit/install.sh: it brings back the saved targets."}
	images, err := savedLUNs(h.Paths.SavedCopy)
	if errors.Is(err, os.ErrNotExist) {
		return healthCheck{ID: c.ID, State: OK, Detail: "no target saved yet"}
	}
	if err != nil {
		c.Detail = "the saved targets are not read: " + err.Error()
		return c
	}
	missing := absent(images)
	served, _ := filepath.Glob(filepath.Join(h.Configfs, "core", "fileio_*", "*", "udev_path"))
	inUse, err := os.ReadFile(h.Paths.Saved)
	copied, _ := os.ReadFile(h.Paths.SavedCopy)
	switch {
	case len(missing) > 0:
		c.Detail = fmt.Sprintf("%d of %d LUN images are missing: %s", len(missing), len(images), strings.Join(missing, ", "))
		c.Remedy = "Do not restore the targets: a host would get an empty disk. Check the pool, then restore the images from a backup copy."
	case len(served) < len(images):
		c.Detail = fmt.Sprintf("%d of %d saved LUNs are served", len(served), len(images))
	case err != nil || !bytes.Equal(inUse, copied):
		return healthCheck{ID: c.ID, State: Warning, Detail: "the targets in use differ from their copy in /persistent", Remedy: "Change any LUN or host group, or run install.sh, to copy them again."}
	default:
		return healthCheck{ID: c.ID, State: OK, Detail: fmt.Sprintf("%d LUNs served, as saved", len(images))}
	}
	return c
}

// Nginx checks the rules that put the kit in the pages of Drive.
func (h Checker) nginx() healthCheck {
	c := healthCheck{ID: "nginx", State: Broken, Remedy: "Run systemctl restart unas-kit-nginx, then read journalctl -u unas-kit-nginx. See After an update of Drive in docs/installation.md."}
	raw, err := os.ReadFile(h.Paths.Nginx)
	if err != nil {
		c.Detail = "the nginx rules of the kit are not applied"
		return c
	}
	bad := []string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && (fields[1] == "refused" || fields[1] == "failed" || fields[1] == "skipped") {
			bad = append(bad, line)
		}
	}
	if len(bad) > 0 {
		c.Detail = "rules not in place: " + strings.Join(bad, "; ")
		return c
	}
	return healthCheck{ID: c.ID, State: OK, Detail: "rules in place"}
}

// installed reads the versions of UniFi OS and of Drive on the NAS.
func (h Checker) installed() map[string]string {
	found := map[string]string{"firmware": "unknown", "drive": "unknown"}
	if raw, err := os.ReadFile(h.Paths.Firmware); err == nil {
		if m := firmwarePattern.FindSubmatch(raw); m != nil {
			found["firmware"] = string(m[1])
		}
	}
	entries, _ := os.ReadDir(h.Paths.DriveUI)
	for _, e := range entries {
		if m := drivePattern.FindStringSubmatch(e.Name()); m != nil {
			found["drive"] = m[1]
		}
	}
	return found
}

// NoteChanges compares the versions with those of the last start, once per
// start, and keeps the new ones for the next start.
func (h *Checker) NoteChanges() {
	now := h.installed()
	var before map[string]string
	if raw, err := os.ReadFile(h.Paths.Seen); err == nil && json.Unmarshal(raw, &before) == nil {
		for _, what := range []string{"firmware", "drive"} {
			if before[what] != now[what] {
				h.Changed = append(h.Changed, fmt.Sprintf("%s changed from %s to %s", what, before[what], now[what]))
			}
		}
	}
	raw, err := json.Marshal(now)
	if err == nil {
		err = storage.ReplaceFile(h.Paths.Seen, raw)
	}
	if err != nil {
		h.Changed = append(h.Changed, "the versions are not kept: "+err.Error())
	}
}

// Versions tells a version of UniFi OS or of Drive the kit was not tried
// with, and one that changed since the last start.
func (h Checker) Versions() healthCheck {
	now := h.installed()
	notes := append([]string{}, h.Changed...)
	if !slices.Contains(testedFirmware, now["firmware"]) {
		notes = append(notes, "UniFi OS "+now["firmware"]+" was not tried with this kit")
	}
	if !slices.Contains(testedDrive, now["drive"]) {
		notes = append(notes, "Drive "+now["drive"]+" was not tried with this kit")
	}
	detail := "UniFi OS " + now["firmware"] + ", Drive " + now["drive"]
	if len(notes) == 0 {
		return healthCheck{ID: "versions", State: OK, Detail: detail}
	}
	return healthCheck{ID: "versions", State: Warning, Detail: detail + ": " + strings.Join(notes, "; "), Remedy: "Check the pages of the kit in Drive, and the other checks."}
}

// OfNAS returns the check of a kit installed in kitDir, whose LIO tree is
// configfs and whose LUN images are in lunDir.
func OfNAS(kitDir, configfs, lunDir string) *Checker {
	return &Checker{Paths: NASPaths(kitDir), Configfs: configfs, LunDir: lunDir, CheckDir: storage.CheckLUNDir}
}

// TellAfter waits for the kit to settle, then writes what is not ok in the
// journal and gives it to tell, on one line. It tells nothing when the service stops first.
func (h Checker) TellAfter(ctx context.Context, grace time.Duration, tell func(found string)) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(grace):
	}
	checks := h.Report()
	found := Summary(checks)
	if found == "" {
		slog.Info("health check after the start: every check is ok")
		return
	}
	level := slog.LevelWarn
	if Worst(checks) == Broken {
		level = slog.LevelError
	}
	slog.Log(ctx, level, "health check after the start", "found", found)
	tell(strings.ReplaceAll(found, "\n", " | "))
}

// Get answers GET /ext/health.
func (h Checker) Get(w http.ResponseWriter, _ *http.Request) {
	checks := h.Report()
	web.WriteJSON(w, http.StatusOK, map[string]any{"state": Worst(checks), "checks": checks})
}

// Summary writes the checks that are not ok, one per line, or nothing.
func Summary(checks []healthCheck) string {
	lines := []string{}
	for _, c := range checks {
		if c.State != OK {
			lines = append(lines, c.ID+" "+c.State+": "+c.Detail)
		}
	}
	return strings.Join(lines, "\n")
}
