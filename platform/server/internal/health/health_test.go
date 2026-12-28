package health_test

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

	"github.com/tommy31/unas-pro-kit/platform/server/internal/health"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi/unifitest"
)

const testKernel = "5.10.216-alpine-unas"

// healthyNAS returns the check of a NAS where everything is in place: one
// LUN saved, served, with its image, on the versions the kit was tried with.
func healthyNAS(t *testing.T) *health.Checker {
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
	return &health.Checker{
		Paths: health.Paths{
			Kernel: at("kernel"), Modules: at("kit", "modules"), Targetctl: at("targetctl"), Saved: at("etc", "saveconfig.json"),
			SavedCopy: at("kit", "saveconfig.json"), Nginx: at("nginx.state"), Firmware: at("version"), DriveUI: at("drive"),
			Seen: at("kit", "ui", "versions.json"),
		},
		Configfs: at("configfs"), LunDir: at("luns"), CheckDir: func(string) error { return nil },
	}
}

// TestHealthyNAS checks that a NAS with everything in place reports no
// problem, by the route too.
func TestHealthyNAS(t *testing.T) {
	h := healthyNAS(t)
	checks := h.Report()
	if health.Worst(checks) != health.OK || health.Summary(checks) != "" || len(checks) != 7 {
		t.Fatalf("got %+v, want seven checks, all ok", checks)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+health.Route, h.Get)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+health.Route, nil)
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
	gone := func(path func(h *health.Checker) string) func(*testing.T, *health.Checker) {
		return func(t *testing.T, h *health.Checker) {
			if err := os.RemoveAll(path(h)); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := []struct {
		name, id, state, says string
		arrange               func(t *testing.T, h *health.Checker)
	}{
		{"a new kernel", "kernel-modules", health.Broken, "no LIO module for the kernel 6.1.0-unas", func(t *testing.T, h *health.Checker) { testkit.Put(t, h.Paths.Kernel, "6.1.0-unas\n") }},
		{"an unreadable kernel release", "kernel-modules", health.Broken, "not read", gone(func(h *health.Checker) string { return h.Paths.Kernel })},
		{"modules not loaded", "lio", health.Broken, "not loaded", gone(func(h *health.Checker) string { return h.Configfs })},
		{"the package removed", "lio-tools", health.Broken, "targetcli-fb is gone", gone(func(h *health.Checker) string { return h.Paths.Targetctl })},
		{"the volume not mounted", "lun-volume", health.Broken, "not a mount", func(_ *testing.T, h *health.Checker) {
			h.CheckDir = func(string) error { return errors.New("not a mount") }
		}},
		{"an image missing", "targets", health.Broken, "1 of 1 LUN images are missing: db1.img", gone(func(h *health.Checker) string { return filepath.Join(h.LunDir, "db1.img") })},
		{"targets not restored", "targets", health.Broken, "0 of 1 saved LUNs are served", gone(func(h *health.Checker) string { return filepath.Join(h.Configfs, "core", "fileio_1") })},
		{"a copy that is not JSON", "targets", health.Broken, "not read", func(t *testing.T, h *health.Checker) { testkit.Put(t, h.Paths.SavedCopy, "{") }},
		{"a copy behind", "targets", health.Warning, "differ from their copy", func(t *testing.T, h *health.Checker) { testkit.Put(t, h.Paths.Saved, `{"storage_objects":[]}`) }},
		{"nginx rules never applied", "nginx", health.Broken, "not applied", gone(func(h *health.Checker) string { return h.Paths.Nginx })},
		{"an nginx rule refused", "nginx", health.Broken, "extension refused nginx -t", func(t *testing.T, h *health.Checker) {
			testkit.Put(t, h.Paths.Nginx, "screens active\nextension refused nginx -t\n")
		}},
		{"a Drive not tried", "versions", health.Warning, "Drive 4.8.0 was not tried", func(t *testing.T, h *health.Checker) {
			gone(func(h *health.Checker) string { return filepath.Join(h.Paths.DriveUI, "swai-4.7.13.js") })(t, h)
			testkit.Put(t, filepath.Join(h.Paths.DriveUI, "swai-4.8.0.js"), "script")
		}},
		{"a firmware not read", "versions", health.Warning, "UniFi OS unknown was not tried", gone(func(h *health.Checker) string { return h.Paths.Firmware })},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := healthyNAS(t)
			c.arrange(t, h)
			checks := h.Report()
			for _, check := range checks {
				if check.ID != c.id {
					continue
				}
				if check.State != c.state || !strings.Contains(check.Detail, c.says) || check.Remedy == "" {
					t.Errorf("got %+v, want %s saying %q, with a remedy", check, c.state, c.says)
				}
				if !strings.Contains(health.Summary(checks), c.id+" "+c.state) {
					t.Errorf("summary %q does not name the check", health.Summary(checks))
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
	if missing, err := health.MissingImages(h.Paths.Saved); err != nil || len(missing) != 0 {
		t.Errorf("healthy: got %v %v, want none", missing, err)
	}
	if err := os.Remove(filepath.Join(h.LunDir, "db1.img")); err != nil {
		t.Fatal(err)
	}
	if missing, err := health.MissingImages(h.Paths.Saved); err != nil || len(missing) != 1 || missing[0] != "db1.img" {
		t.Errorf("image gone: got %v %v, want db1.img", missing, err)
	}
	testkit.Put(t, h.Paths.Saved, "{")
	if _, err := health.MissingImages(h.Paths.Saved); err == nil {
		t.Error("a configuration that is not JSON was read")
	}
	if missing, err := health.MissingImages(filepath.Join(h.LunDir, "none.json")); err != nil || missing != nil {
		t.Errorf("no configuration yet: got %v %v, want none", missing, err)
	}
}

// TestHealthWithoutTargets checks that a NAS with no LUN yet is not broken.
func TestHealthWithoutTargets(t *testing.T) {
	h := healthyNAS(t)
	if err := os.Remove(h.Paths.SavedCopy); err != nil {
		t.Fatal(err)
	}
	if got := h.Targets(); got.State != health.OK {
		t.Errorf("got %+v, want ok", got)
	}
}

// TestHealthNotesAVersionChange checks that an update is told at the start
// that follows it, and not at the next one.
func TestHealthNotesAVersionChange(t *testing.T) {
	h := healthyNAS(t)
	h.NoteChanges()
	if got := h.Versions(); got.State != health.OK || got.Detail != "UniFi OS 6.0.20, Drive 4.7.13" {
		t.Fatalf("first start: %+v, want ok", got)
	}
	testkit.Put(t, h.Paths.Firmware, "UNASPRO.al324.v6.1.3.def.270110.0900\n")
	h.Changed = nil
	h.NoteChanges()
	if got := h.Versions(); got.State != health.Warning || !strings.Contains(got.Detail, "firmware changed from 6.0.20 to 6.1.3") {
		t.Errorf("start after an update: %+v, want the change told", got)
	}
	h.Changed = nil
	h.NoteChanges()
	if got := h.Versions(); strings.Contains(got.Detail, "changed") {
		t.Errorf("next start: %+v, want no change told", got)
	}
	h.Changed, h.Paths.Seen = nil, filepath.Join(h.Paths.Seen, "missing", "versions.json")
	h.NoteChanges()
	if got := h.Versions(); !strings.Contains(got.Detail, "the versions are not kept") {
		t.Errorf("versions that cannot be written: %+v, want it told", got)
	}
}

// TestHealthToldAfterTheStart checks that what is still broken once the kit
// settled is logged and told to the owner, and that a healthy NAS, or a
// service that stops first, tells nothing.
func TestHealthToldAfterTheStart(t *testing.T) {
	journal := testkit.CaptureJournal(t)
	f := unifitest.NewUniFiOS(t)
	n := unifitest.Notifier(t, f)
	tell := func(found string) { n.Raise(unifi.KitBroken, found) }
	h := healthyNAS(t)
	h.TellAfter(context.Background(), 0, tell)
	n.Pending.Wait()
	if got := f.Asked("/alarms/events"); len(got) != 0 || !strings.Contains(journal.String(), "every check is ok") {
		t.Errorf("healthy: %v, want no alarm and a line in the journal", got)
	}
	if err := os.Remove(h.Paths.Targetctl); err != nil {
		t.Fatal(err)
	}
	testkit.Put(t, h.Paths.Saved, `{"storage_objects":[]}`)
	stopped, stop := context.WithCancel(context.Background())
	stop()
	h.TellAfter(stopped, time.Hour, tell)
	h.TellAfter(context.Background(), 0, tell)
	n.Pending.Wait()
	got := f.Asked("/alarms/events")
	if len(got) != 1 || !strings.Contains(got[0], `"id":"kit.broken"`) || !strings.Contains(got[0], "lio-tools broken: the package targetcli-fb is gone") || !strings.Contains(got[0], " | targets warning") {
		t.Errorf("got %v, want one alarm that names both checks", got)
	}
	if logged := journal.String(); !strings.Contains(logged, `level=ERROR msg="health check after the start"`) {
		t.Errorf("the journal must tell what is broken: %s", logged)
	}
	testkit.Put(t, h.Paths.Targetctl, "command")
	h.TellAfter(context.Background(), 0, func(string) {})
	if logged := journal.String(); !strings.Contains(logged, `level=WARN msg="health check after the start"`) {
		t.Errorf("a warning alone must be logged as one: %s", logged)
	}
}

// TestOfNAS checks the places the check reads on a real NAS.
func TestOfNAS(t *testing.T) {
	h := health.OfNAS("/persistent/unas-kit", "/sys/kernel/config/target", "/mnt/iscsi")
	if h.Paths.Modules != "/persistent/unas-kit/modules" || h.Paths.Seen != "/persistent/unas-kit/state/versions.json" || h.LunDir != "/mnt/iscsi" || h.Configfs != "/sys/kernel/config/target" || h.CheckDir == nil {
		t.Errorf("got %+v", h)
	}
}

// TestHealthTellsTheSystemLogs checks the check of the System Logs of Drive:
// there only when the kit writes to them, a warning when Drive changed them.
func TestHealthTellsTheSystemLogs(t *testing.T) {
	h := healthyNAS(t)
	h.SystemLogs = func() error { return nil }
	checks := h.Report()
	if len(checks) != 8 || health.Worst(checks) != health.OK {
		t.Fatalf("got %+v, want eight checks, all ok", checks)
	}
	h.SystemLogs = func() error { return errors.New("LunRemovedV1 reads otherwise") }
	checks = h.Report()
	if health.Worst(checks) != health.Warning || !strings.Contains(health.Summary(checks), "LunRemovedV1 reads otherwise") {
		t.Errorf("got %s: %s, want a warning that says why", health.Worst(checks), health.Summary(checks))
	}
}
