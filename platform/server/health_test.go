package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unas-kitd/internal/lio"
	"unas-kitd/internal/testkit"
	"unas-kitd/internal/unifi"
)

const testKernel = "5.10.216-alpine-unas"

// healthyNAS returns the check of a NAS where everything is in place: one
// LUN saved, served, with its image, on the versions the kit was tried with.
func healthyNAS(t *testing.T) *health {
	t.Helper()
	root := t.TempDir()
	at := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	saved := `{"storage_objects":[{"plugin":"fileio","dev":"` + at("luns", "db1.img") + `"},{"plugin":"block","dev":"/dev/sda"}]}`
	files := map[string]string{
		at("kernel"): testKernel + "\n",
		at("kit", "modules", testKernel, "target_core_mod.ko"): "module",
		at("targetctl"): "command",
		at("configfs", "core", "fileio_1", "db1", "udev_path"): at("luns", "db1.img"),
		at("luns", "db1.img"):              "image",
		at("etc", "saveconfig.json"):       saved,
		at("kit", "saveconfig.json"):       saved,
		at("nginx.state"):                  "screens active\nextension active swai-4.7.13.js\nkubernetes off\n",
		at("version"):                      "UNASPRO.al324.v6.0.20.abc.261128.1313\n",
		at("drive", "swai-4.7.13.js"):      "script",
		at("drive", "swai.js.LICENSE.txt"): "licence",
	}
	for path, content := range files {
		testkit.Put(t, path, content)
	}
	if err := os.MkdirAll(at("kit", "ui"), 0o700); err != nil {
		t.Fatal(err)
	}
	return &health{
		paths: healthPaths{
			kernel: at("kernel"), modules: at("kit", "modules"), targetctl: at("targetctl"), saved: at("etc", "saveconfig.json"),
			savedCopy: at("kit", "saveconfig.json"), nginx: at("nginx.state"), firmware: at("version"), driveUI: at("drive"),
			seen: at("kit", "ui", "versions.json"),
		},
		configfs: at("configfs"), lunDir: at("luns"), checkDir: func(string) error { return nil },
	}
}

// TestHealthyNAS checks that a NAS with everything in place reports no
// problem, by the route too.
func TestHealthyNAS(t *testing.T) {
	h := healthyNAS(t)
	checks := h.report()
	if worst(checks) != healthOK || summary(checks) != "" || len(checks) != 7 {
		t.Fatalf("got %+v, want seven checks, all ok", checks)
	}
	srv := httptest.NewServer(newServer("127.0.0.1:0", api{readRoles: []string{"owner"}, lio: lio.Reader{Root: h.configfs}, health: h}, nil).Handler)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+healthRoute, nil)
	req.Header.Set("X-UserId", testkit.User)
	req.Header.Set("X-UserRole", "owner")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := make([]byte, 4096)
	n, _ := resp.Body.Read(body)
	if answer := string(body[:n]); resp.StatusCode != http.StatusOK || !strings.HasPrefix(answer, `{"checks":[{"id":"kernel-modules","state":"ok"`) || !strings.Contains(answer, `"state":"ok"}`) {
		t.Errorf("route: got %d %s, want the checks and the state ok", resp.StatusCode, answer)
	}
}

// TestHealthFindsWhatAnUpdateBreaks checks each thing an update can break:
// the check that tells it, its state, and what it says.
func TestHealthFindsWhatAnUpdateBreaks(t *testing.T) {
	gone := func(path func(h *health) string) func(*testing.T, *health) {
		return func(t *testing.T, h *health) {
			if err := os.RemoveAll(path(h)); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := []struct {
		name, id, state, says string
		arrange               func(t *testing.T, h *health)
	}{
		{"a new kernel", "kernel-modules", healthBroken, "no LIO module for the kernel 6.1.0-unas", func(t *testing.T, h *health) { testkit.Put(t, h.paths.kernel, "6.1.0-unas\n") }},
		{"an unreadable kernel release", "kernel-modules", healthBroken, "not read", gone(func(h *health) string { return h.paths.kernel })},
		{"modules not loaded", "lio", healthBroken, "not loaded", gone(func(h *health) string { return h.configfs })},
		{"the package removed", "lio-tools", healthBroken, "targetcli-fb is gone", gone(func(h *health) string { return h.paths.targetctl })},
		{"the volume not mounted", "lun-volume", healthBroken, "not a mount", func(_ *testing.T, h *health) {
			h.checkDir = func(string) error { return errors.New("not a mount") }
		}},
		{"an image missing", "targets", healthBroken, "1 of 1 LUN images are missing: db1.img", gone(func(h *health) string { return filepath.Join(h.lunDir, "db1.img") })},
		{"targets not restored", "targets", healthBroken, "0 of 1 saved LUNs are served", gone(func(h *health) string { return filepath.Join(h.configfs, "core", "fileio_1") })},
		{"a copy that is not JSON", "targets", healthBroken, "not read", func(t *testing.T, h *health) { testkit.Put(t, h.paths.savedCopy, "{") }},
		{"a copy behind", "targets", healthWarning, "differ from their copy", func(t *testing.T, h *health) { testkit.Put(t, h.paths.saved, `{"storage_objects":[]}`) }},
		{"nginx rules never applied", "nginx", healthBroken, "not applied", gone(func(h *health) string { return h.paths.nginx })},
		{"an nginx rule refused", "nginx", healthBroken, "extension refused nginx -t", func(t *testing.T, h *health) {
			testkit.Put(t, h.paths.nginx, "screens active\nextension refused nginx -t\n")
		}},
		{"a Drive not tried", "versions", healthWarning, "Drive 4.8.0 was not tried", func(t *testing.T, h *health) {
			gone(func(h *health) string { return filepath.Join(h.paths.driveUI, "swai-4.7.13.js") })(t, h)
			testkit.Put(t, filepath.Join(h.paths.driveUI, "swai-4.8.0.js"), "script")
		}},
		{"a firmware not read", "versions", healthWarning, "UniFi OS unknown was not tried", gone(func(h *health) string { return h.paths.firmware })},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := healthyNAS(t)
			c.arrange(t, h)
			checks := h.report()
			for _, check := range checks {
				if check.ID != c.id {
					continue
				}
				if check.State != c.state || !strings.Contains(check.Detail, c.says) || check.Remedy == "" {
					t.Errorf("got %+v, want %s saying %q, with a remedy", check, c.state, c.says)
				}
				if !strings.Contains(summary(checks), c.id+" "+c.state) {
					t.Errorf("summary %q does not name the check", summary(checks))
				}
				return
			}
			t.Errorf("no check %s in %+v", c.id, checks)
		})
	}
}

// TestMissingImages checks what keeps the targets from being restored: a
// saved LUN without its image, and a configuration that cannot be read.
func TestMissingImages(t *testing.T) {
	h := healthyNAS(t)
	if missing, err := missingImages(h.paths.saved); err != nil || len(missing) != 0 {
		t.Errorf("healthy: got %v %v, want none", missing, err)
	}
	if err := os.Remove(filepath.Join(h.lunDir, "db1.img")); err != nil {
		t.Fatal(err)
	}
	if missing, err := missingImages(h.paths.saved); err != nil || len(missing) != 1 || missing[0] != "db1.img" {
		t.Errorf("image gone: got %v %v, want db1.img", missing, err)
	}
	testkit.Put(t, h.paths.saved, "{")
	if _, err := missingImages(h.paths.saved); err == nil {
		t.Error("a configuration that is not JSON was read")
	}
	if missing, err := missingImages(filepath.Join(h.lunDir, "none.json")); err != nil || missing != nil {
		t.Errorf("no configuration yet: got %v %v, want none", missing, err)
	}
}

// TestHealthWithoutTargets checks that a NAS with no LUN yet is not broken.
func TestHealthWithoutTargets(t *testing.T) {
	h := healthyNAS(t)
	if err := os.Remove(h.paths.savedCopy); err != nil {
		t.Fatal(err)
	}
	if got := h.targets(); got.State != healthOK {
		t.Errorf("got %+v, want ok", got)
	}
}

// TestHealthNotesAVersionChange checks that an update is told at the start
// that follows it, and not at the next one.
func TestHealthNotesAVersionChange(t *testing.T) {
	h := healthyNAS(t)
	h.noteChanges()
	if got := h.versions(); got.State != healthOK || got.Detail != "UniFi OS 6.0.20, Drive 4.7.13" {
		t.Fatalf("first start: %+v, want ok", got)
	}
	testkit.Put(t, h.paths.firmware, "UNASPRO.al324.v6.1.3.def.270110.0900\n")
	h.changed = nil
	h.noteChanges()
	if got := h.versions(); got.State != healthWarning || !strings.Contains(got.Detail, "firmware changed from 6.0.20 to 6.1.3") {
		t.Errorf("start after an update: %+v, want the change told", got)
	}
	h.changed = nil
	h.noteChanges()
	if got := h.versions(); strings.Contains(got.Detail, "changed") {
		t.Errorf("next start: %+v, want no change told", got)
	}
	h.changed, h.paths.seen = nil, filepath.Join(h.paths.seen, "missing", "versions.json")
	h.noteChanges()
	if got := h.versions(); !strings.Contains(got.Detail, "the versions are not kept") {
		t.Errorf("versions that cannot be written: %+v, want it told", got)
	}
}

// TestHealthToldAfterTheStart checks that what is still broken once the kit
// settled is logged and told to the owner, and that a healthy NAS, or a
// service that stops first, tells nothing.
func TestHealthToldAfterTheStart(t *testing.T) {
	journal := testkit.CaptureJournal(t)
	f := newFakeUniFiOS(t)
	n := testNotifier(t, f)
	h := healthyNAS(t)
	h.tellAfter(context.Background(), 0, n)
	n.Pending.Wait()
	if got := f.asked("/alarms/events"); len(got) != 0 || !strings.Contains(journal.String(), "every check is ok") {
		t.Errorf("healthy: %v, want no alarm and a line in the journal", got)
	}
	if err := os.Remove(h.paths.targetctl); err != nil {
		t.Fatal(err)
	}
	testkit.Put(t, h.paths.saved, `{"storage_objects":[]}`)
	stopped, stop := context.WithCancel(context.Background())
	stop()
	h.tellAfter(stopped, time.Hour, n)
	h.tellAfter(context.Background(), 0, n)
	n.Pending.Wait()
	got := f.asked("/alarms/events")
	if len(got) != 1 || !strings.Contains(got[0], `"id":"kit.broken"`) || !strings.Contains(got[0], "lio-tools broken: the package targetcli-fb is gone") || !strings.Contains(got[0], " | targets warning") {
		t.Errorf("got %v, want one alarm that names both checks", got)
	}
	if logged := journal.String(); !strings.Contains(logged, "ERROR health check after the start:") {
		t.Errorf("the journal must tell what is broken: %s", logged)
	}
	testkit.Put(t, h.paths.targetctl, "command")
	h.tellAfter(context.Background(), 0, nil)
	if logged := journal.String(); !strings.Contains(logged, "WARNING health check after the start:") {
		t.Errorf("a warning alone must be logged as one: %s", logged)
	}
}

// TestHealthOfTheSettings checks the places the service reads on a real NAS.
func TestHealthOfTheSettings(t *testing.T) {
	s := validSettings(t)
	s.kitDir, s.lunDir = "/persistent/unas-kit", "/mnt/iscsi"
	h := s.health()
	if h.paths.modules != "/persistent/unas-kit/modules" || h.paths.seen != "/persistent/unas-kit/ui/versions.json" || h.lunDir != "/mnt/iscsi" || h.configfs != s.configfs {
		t.Errorf("got %+v", h)
	}
}

// TestDeclareAlarmOfANewTrigger checks that a kit that adds a trigger
// creates its alarm alone, and leaves the alarms the owner may have deleted.
func TestDeclareAlarmOfANewTrigger(t *testing.T) {
	testkit.CaptureJournal(t)
	f := newFakeUniFiOS(t)
	n := testNotifier(t, f)
	testkit.Put(t, n.Marker, unifi.BackupFailed+"\n"+unifi.SnapshotFailed+"\n"+unifi.VolumeLow+"\n"+unifi.VolumeFull+"\n")
	if err := n.Declare(context.Background()); err != nil {
		t.Fatal(err)
	}
	created := f.asked("POST /api/v1/alarms drive ")
	if len(created) != 1 || !strings.Contains(created[0], `"id":"unas-kit:kit.broken"`) {
		t.Errorf("got %v, want the alarm of the new trigger alone", created)
	}
	if raw, _ := os.ReadFile(n.Marker); !strings.HasSuffix(string(raw), unifi.KitBroken+"\n") {
		t.Errorf("marker %q does not list the new trigger", raw)
	}
}
