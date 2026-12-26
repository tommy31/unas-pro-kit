package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unas-kitd/internal/storage"
	"unas-kitd/internal/unifi"
	"unas-kitd/internal/web"
)

const (
	healthRoute = web.APIPrefix + "ext/health"

	healthOK      = "ok"
	healthWarning = "warning"
	healthBroken  = "broken"

	// healthGrace is the time the units of the kit get to settle after a
	// start, before what is still broken is told: the nginx rules are put
	// back after the service, and a boot takes over a minute.
	healthGrace = 3 * time.Minute
)

// Versions the kit was tried with: another one is told, not refused.
var (
	testedFirmware = []string{"6.0.20"}
	testedDrive    = []string{"4.6.4", "4.7.13"}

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

// healthPaths are the places of the NAS the checks read.
type healthPaths struct {
	kernel    string // release of the running kernel
	modules   string // LIO modules of the kit, one directory per kernel release
	targetctl string // command of the package that restores the targets
	saved     string // targets as LIO saves them
	savedCopy string // their copy, which a firmware update keeps
	nginx     string // state of the nginx rules of the kit
	firmware  string // version of UniFi OS
	driveUI   string // scripts of Drive, whose main one carries its version
	seen      string // versions at the last start
}

// nasPaths returns the places of a real NAS, for a kit installed in dir.
func nasPaths(dir string) healthPaths {
	return healthPaths{
		kernel: "/proc/sys/kernel/osrelease", modules: filepath.Join(dir, "modules"), targetctl: "/usr/bin/targetctl",
		saved: "/etc/rtslib-fb-target/saveconfig.json", savedCopy: filepath.Join(dir, "saveconfig.json"),
		nginx: "/run/unas-kit-nginx.state", firmware: "/usr/lib/version", driveUI: "/usr/share/unifi-drive/ui",
		seen: filepath.Join(dir, "ui", "versions.json"),
	}
}

// health tells what works after a start: an update of UniFi OS keeps the
// units of the kit and removes the packages it added, and may change the
// kernel its modules were built for.
type health struct {
	paths    healthPaths
	configfs string
	lunDir   string
	checkDir func(dir string) error
	// changed tells the versions that changed between the last start and this one.
	changed []string
}

// report runs every check.
func (h health) report() []healthCheck {
	return []healthCheck{h.modules(), h.lio(), h.tools(), h.volume(), h.targets(), h.nginx(), h.versions()}
}

// worst returns the state of a report: broken, warning or ok.
func worst(checks []healthCheck) string {
	state := healthOK
	for _, c := range checks {
		if c.State == healthBroken {
			return healthBroken
		}
		if c.State == healthWarning {
			state = healthWarning
		}
	}
	return state
}

// modules checks that the kit has LIO modules built for the running kernel.
func (h health) modules() healthCheck {
	c := healthCheck{ID: "kernel-modules", State: healthBroken, Remedy: "Build the modules for this kernel and copy them: steps 2, 3 and 6 of docs/installation.md."}
	release, err := os.ReadFile(h.paths.kernel)
	if err != nil {
		c.Detail = "the kernel release is not read: " + err.Error()
		return c
	}
	kernel := strings.TrimSpace(string(release))
	if _, err := os.Stat(filepath.Join(h.paths.modules, kernel, "target_core_mod.ko")); err != nil {
		c.Detail = "no LIO module for the kernel " + kernel + ": a firmware update changed it"
		return c
	}
	return healthCheck{ID: c.ID, State: healthOK, Detail: "built for the kernel " + kernel}
}

// lio checks that the kernel has its iSCSI target loaded.
func (h health) lio() healthCheck {
	if _, err := os.Stat(filepath.Join(h.configfs, "core")); err != nil {
		return healthCheck{ID: "lio", State: healthBroken, Detail: "the iSCSI target of the kernel is not loaded", Remedy: "Run bash /persistent/unas-kit/load-modules.sh, then install.sh."}
	}
	return healthCheck{ID: "lio", State: healthOK, Detail: "loaded"}
}

// tools checks the package that restores the targets at boot: a firmware
// update removes it.
func (h health) tools() healthCheck {
	if _, err := os.Stat(h.paths.targetctl); err != nil {
		return healthCheck{ID: "lio-tools", State: healthBroken, Detail: "the package targetcli-fb is gone: a firmware update removes it, and no target is restored without it", Remedy: "Install it again and run install.sh: steps 7 and 9 of docs/installation.md."}
	}
	return healthCheck{ID: "lio-tools", State: healthOK, Detail: "installed"}
}

// volume checks the volume that holds the LUN images.
func (h health) volume() healthCheck {
	if err := h.checkDir(h.lunDir); err != nil {
		return healthCheck{ID: "lun-volume", State: healthBroken, Detail: err.Error(), Remedy: "See Recovery in docs/installation.md: the images are on the pool, not lost."}
	}
	return healthCheck{ID: "lun-volume", State: healthOK, Detail: h.lunDir + " is mounted"}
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

// missingImages returns the LUN images a saved configuration names and the
// disk does not hold. A NAS with no configuration yet misses none.
func missingImages(saved string) ([]string, error) {
	images, err := savedLUNs(saved)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return absent(images), nil
}

// targets checks that every saved LUN has its image and is served, and that
// the copy a firmware update keeps is the configuration in use.
func (h health) targets() healthCheck {
	c := healthCheck{ID: "targets", State: healthBroken, Remedy: "Run bash /persistent/unas-kit/install.sh: it brings back the saved targets."}
	images, err := savedLUNs(h.paths.savedCopy)
	if errors.Is(err, os.ErrNotExist) {
		return healthCheck{ID: c.ID, State: healthOK, Detail: "no target saved yet"}
	}
	if err != nil {
		c.Detail = "the saved targets are not read: " + err.Error()
		return c
	}
	missing := absent(images)
	served, _ := filepath.Glob(filepath.Join(h.configfs, "core", "fileio_*", "*", "udev_path"))
	inUse, err := os.ReadFile(h.paths.saved)
	copied, _ := os.ReadFile(h.paths.savedCopy)
	switch {
	case len(missing) > 0:
		c.Detail = fmt.Sprintf("%d of %d LUN images are missing: %s", len(missing), len(images), strings.Join(missing, ", "))
		c.Remedy = "Do not restore the targets: a host would get an empty disk. Check the pool, then restore the images from a backup copy."
	case len(served) < len(images):
		c.Detail = fmt.Sprintf("%d of %d saved LUNs are served", len(served), len(images))
	case err != nil || !bytes.Equal(inUse, copied):
		return healthCheck{ID: c.ID, State: healthWarning, Detail: "the targets in use differ from their copy in /persistent", Remedy: "Change any LUN or host group, or run install.sh, to copy them again."}
	default:
		return healthCheck{ID: c.ID, State: healthOK, Detail: fmt.Sprintf("%d LUNs served, as saved", len(images))}
	}
	return c
}

// nginx checks the rules that put the kit in the pages of Drive.
func (h health) nginx() healthCheck {
	c := healthCheck{ID: "nginx", State: healthBroken, Remedy: "Run systemctl restart unas-kit-nginx, then read journalctl -u unas-kit-nginx. See After an update of Drive in docs/installation.md."}
	raw, err := os.ReadFile(h.paths.nginx)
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
	return healthCheck{ID: c.ID, State: healthOK, Detail: "rules in place"}
}

// installed reads the versions of UniFi OS and of Drive on the NAS.
func (h health) installed() map[string]string {
	found := map[string]string{"firmware": "unknown", "drive": "unknown"}
	if raw, err := os.ReadFile(h.paths.firmware); err == nil {
		if m := firmwarePattern.FindSubmatch(raw); m != nil {
			found["firmware"] = string(m[1])
		}
	}
	entries, _ := os.ReadDir(h.paths.driveUI)
	for _, e := range entries {
		if m := drivePattern.FindStringSubmatch(e.Name()); m != nil {
			found["drive"] = m[1]
		}
	}
	return found
}

// noteChanges compares the versions with those of the last start, once per
// start, and keeps the new ones for the next start.
func (h *health) noteChanges() {
	now := h.installed()
	var before map[string]string
	if raw, err := os.ReadFile(h.paths.seen); err == nil && json.Unmarshal(raw, &before) == nil {
		for _, what := range []string{"firmware", "drive"} {
			if before[what] != now[what] {
				h.changed = append(h.changed, fmt.Sprintf("%s changed from %s to %s", what, before[what], now[what]))
			}
		}
	}
	raw, err := json.Marshal(now)
	if err == nil {
		err = storage.ReplaceFile(h.paths.seen, raw)
	}
	if err != nil {
		h.changed = append(h.changed, "the versions are not kept: "+err.Error())
	}
}

// versions tells a version of UniFi OS or of Drive the kit was not tried
// with, and one that changed since the last start.
func (h health) versions() healthCheck {
	now := h.installed()
	notes := append([]string{}, h.changed...)
	if !slices.Contains(testedFirmware, now["firmware"]) {
		notes = append(notes, "UniFi OS "+now["firmware"]+" was not tried with this kit")
	}
	if !slices.Contains(testedDrive, now["drive"]) {
		notes = append(notes, "Drive "+now["drive"]+" was not tried with this kit")
	}
	detail := "UniFi OS " + now["firmware"] + ", Drive " + now["drive"]
	if len(notes) == 0 {
		return healthCheck{ID: "versions", State: healthOK, Detail: detail}
	}
	return healthCheck{ID: "versions", State: healthWarning, Detail: detail + ": " + strings.Join(notes, "; "), Remedy: "Check the pages of the kit in Drive, and the other checks."}
}

// tellAfter waits for the kit to settle, then writes what is not ok in the
// journal and tells the owner. It tells nothing when the service stops first.
func (h health) tellAfter(ctx context.Context, grace time.Duration, alarms *unifi.Notifier) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(grace):
	}
	checks := h.report()
	found := summary(checks)
	if found == "" {
		log.Printf("INFO health check after the start: every check is ok")
		return
	}
	level := "WARNING"
	if worst(checks) == healthBroken {
		level = "ERROR"
	}
	log.Printf("%s health check after the start:\n%s", level, found)
	alarms.Raise(unifi.KitBroken, strings.ReplaceAll(found, "\n", " | "))
}

// get answers GET /ext/health.
func (h health) get(w http.ResponseWriter, _ *http.Request) {
	checks := h.report()
	web.WriteJSON(w, http.StatusOK, map[string]any{"state": worst(checks), "checks": checks})
}

// summary writes the checks that are not ok, one per line, or nothing.
func summary(checks []healthCheck) string {
	lines := []string{}
	for _, c := range checks {
		if c.State != healthOK {
			lines = append(lines, c.ID+" "+c.State+": "+c.Detail)
		}
	}
	return strings.Join(lines, "\n")
}
