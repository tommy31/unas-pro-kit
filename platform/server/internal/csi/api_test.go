package csi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	csiToken   = "0123456789abcdef0123456789abcdef"
	csiBase    = "iqn.2026-12.lan.unas"
	csiVolume  = "pvc-0a1b2c3d"
	csiTarget  = csiBase + ":" + csiVolume
	csiNode    = "iqn.2017-11.dev.talos:0123456789abcdef0123456789abcdef"
	csiOther   = "iqn.2017-11.dev.talos:00000000000000000000000000000000"
	volumeBody = `{"sizeBytes":1048576,"thick":false,"writeCache":false}`
)

// silent drops the events a service raises.
type silent struct{}

func (silent) Raise(string, string) {}

// csiSetup is the CSI API over a fake LIO tree. The LUNs and the snapshots
// of Drive are served next to it, over the same LIO store.
type csiSetup struct {
	lio       *testkit.Changer
	journal   *testkit.Journal
	lunDir    string
	volume    *testkit.Volume
	space     *space.Service
	snapshots *snapshot.Service
	store     *lio.Store
	csi       *httptest.Server
	h         http.Handler
}

// newCSISetup starts the CSI API with a known token.
func newCSISetup(t *testing.T) csiSetup {
	t.Helper()
	root := testkit.FakeLIO(t)
	s := csiSetup{lio: &testkit.Changer{T: t, Root: root}, journal: testkit.CaptureJournal(t), lunDir: t.TempDir(), volume: testkit.NewVolume()}
	s.store = lio.NewStore(lio.Reader{Root: root}, s.lio)
	s.space = &space.Service{Volume: s.volume, Notify: silent{}, LunDir: s.lunDir}
	luns := &lun.Service{LIO: s.store, PoolID: testkit.Pool, Dir: s.lunDir, Volume: s.volume}
	s.snapshots = &snapshot.Service{LIO: s.store, Dir: s.lunDir, Volume: s.volume, Space: s.space, LUNs: luns, Notify: silent{}, Now: testkit.FixedNow, Extents: storage.FileExtents}
	luns.Snapshots = s.snapshots
	gate := web.Changes{Roles: []string{"owner"}, Lock: s.store}
	mux := http.NewServeMux()
	lun.Handler{LUNs: luns, Changes: gate}.WriteRoutes(mux)
	snapshot.Handler{Snapshots: s.snapshots, Changes: gate}.ReadRoutes(mux)
	snapshot.Handler{Snapshots: s.snapshots, Changes: gate}.WriteRoutes(mux)
	s.h = testkit.OverHTTP(t, mux)
	api := API{LIO: s.store, Dir: s.lunDir, Volume: s.volume, Snapshots: s.snapshots, LUNs: luns, Base: csiBase, Token: []byte(csiToken)}
	s.csi = httptest.NewServer(NewServer("127.0.0.1:0", api).Handler)
	t.Cleanup(s.csi.Close)
	return s
}

// send sends a call of Drive as the owner with a valid CSRF token, unless headers say otherwise.
func (s csiSetup) send(t *testing.T, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	return testkit.Call(t, s.h, method, web.DrivePrefix+path, body, headers)
}

// images lists the files left in the LUN directory.
func (s csiSetup) images(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(s.lunDir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// reserve gives the service the default reserve, on a volume that has the
// given share of its space free.
func (s csiSetup) reserve(freePercent int64) {
	const volumeBytes = int64(100) << 30
	s.space.Reserve = space.Reserve{WarnPercent: 15, BlockPercent: 10}
	s.volume.Total = func(string) (int64, error) { return volumeBytes, nil }
	s.volume.Free = func(string) (int64, error) { return volumeBytes / 100 * freePercent, nil }
}

// call sends one CSI call with the given Authorization header and returns status and body.
func (s csiSetup) call(t *testing.T, method, path, body, authorization string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.csi.URL+csiPrefix+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, strings.TrimSpace(string(raw))
}

// as sends one CSI call as the driver.
func (s csiSetup) as(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	return s.call(t, method, path, body, "Bearer "+csiToken)
}

// connect marks a host of the volume target as holding a session.
func (s csiSetup) connect(t *testing.T, iqn string) {
	t.Helper()
	testkit.Put(t, filepath.Join(s.lio.Root, "iscsi", csiTarget, lio.PortalGroup, "acls", iqn, "info"), "InitiatorName: "+iqn)
}

// TestCSINeedsTheToken checks that nothing is read or changed without the token of the driver.
func TestCSINeedsTheToken(t *testing.T) {
	for name, authorization := range map[string]string{
		"no header": "", "wrong token": "Bearer " + strings.Repeat("x", 32), "wrong scheme": "Basic " + csiToken,
		"UniFi headers only": "",
	} {
		s := newCSISetup(t)
		for _, c := range [][2]string{{http.MethodPut, "volumes/" + csiVolume}, {http.MethodGet, "volumes/" + csiVolume}, {http.MethodDelete, "volumes/" + csiVolume}} {
			status, body := s.call(t, c[0], c[1], volumeBody, authorization)
			if status != http.StatusUnauthorized || testkit.ErrCode(t, body) != "ErrForbidden" {
				t.Errorf("%s %s: got %d %s, want 401", name, c[0], status, body)
			}
		}
		if len(s.lio.Ops) != 0 || s.journal.Applied() != 0 || len(s.images(t)) != 0 {
			t.Errorf("%s: something happened without the token: %v %q %v", name, s.lio.Ops, s.journal.String(), s.images(t))
		}
	}
}

// TestCSIPutVolume checks the image, the two changes sent to LIO, the answer, and that a repeat changes nothing.
func TestCSIPutVolume(t *testing.T) {
	s := newCSISetup(t)
	want := `{"name":"` + csiVolume + `","sizeBytes":1048576,"targetIqn":"` + csiTarget + `","lun":0,"initiators":[],"activeInitiators":[]}`
	status, body := s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	if status != http.StatusOK || body != want {
		t.Fatalf("got %d %s\nwant 200 %s", status, body, want)
	}
	if !cmp.Equal(s.lio.Ops, []string{"create_lun", "create_target"}) || !cmp.Equal(s.images(t), []string{csiVolume + ".img"}) {
		t.Errorf("sent %v, images %v", s.lio.Ops, s.images(t))
	}
	wantTarget := map[string]any{"iqn": csiTarget, "alias": csiVolume, "enabled": true, "backstores": []string{csiVolume}, "initiators": []map[string]string{}}
	if !cmp.Equal(s.lio.Params, wantTarget) {
		t.Errorf("create_target %v\nwant %v", s.lio.Params, wantTarget)
	}
	if info, err := os.Stat(filepath.Join(s.lunDir, csiVolume+".img")); err != nil || info.Size() != 1048576 {
		t.Errorf("image: %v %v", info, err)
	}
	if status, body = s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody); status != http.StatusOK || body != want || len(s.lio.Ops) != 2 {
		t.Errorf("repeat: got %d %s, sent %v, want the same answer and no new change", status, body, s.lio.Ops)
	}
	status, body = s.as(t, http.MethodPut, "volumes/"+csiVolume, `{"sizeBytes":2097152}`)
	if status != http.StatusConflict || testkit.ErrCode(t, body) != "ErrConflict" || len(s.lio.Ops) != 2 {
		t.Errorf("other size: got %d %s, want 409 and no change", status, body)
	}
	if !strings.Contains(s.journal.String(), "level=INFO msg=applied method=PUT path=/csi/v1/volumes/"+csiVolume) {
		t.Errorf("the change is missing from the journal: %s", s.journal.String())
	}
}

// TestCSIPutVolumeRefusals checks what is refused before anything is created.
func TestCSIPutVolumeRefusals(t *testing.T) {
	cases := map[string][2]string{
		"name outside pvc-":   {"volumes/vm1", volumeBody},
		"upper-case name":     {"volumes/pvc-ABC", volumeBody},
		"name of a Drive LUN": {"volumes/db1", volumeBody},
		"too long name":       {"volumes/pvc-" + strings.Repeat("a", 60), volumeBody},
		"not JSON object":     {"volumes/" + csiVolume, `[]`},
		"too small":           {"volumes/" + csiVolume, `{"sizeBytes":4096}`},
		"too large":           {"volumes/" + csiVolume, `{"sizeBytes":2000000000000000}`},
		"not whole sectors":   {"volumes/" + csiVolume, `{"sizeBytes":1048577}`},
		"more than is free":   {"volumes/" + csiVolume, `{"sizeBytes":900000000000000}`},
	}
	for name, c := range cases {
		s := newCSISetup(t)
		status, body := s.as(t, http.MethodPut, c[0], c[1])
		if status != http.StatusBadRequest || len(s.lio.Ops) != 0 || len(s.images(t)) != 0 {
			t.Errorf("%s: got %d %s, sent %v, images %v, want 400 and nothing created", name, status, body, s.lio.Ops, s.images(t))
		}
	}
	s := newCSISetup(t)
	if _, body := s.as(t, http.MethodPut, "volumes/"+csiVolume, `{"sizeBytes":900000000000000}`); !strings.Contains(body, "not enough free space") {
		t.Errorf("the driver recognises a full pool by this message: %s", body)
	}
}

// TestCSIPutVolumeFailures checks that a failure leaves nothing half-made that a repeat cannot complete.
func TestCSIPutVolumeFailures(t *testing.T) {
	s := newCSISetup(t)
	s.volume.CheckDir = func(string) error { return os.ErrNotExist }
	if status, body := s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody); status != http.StatusServiceUnavailable || testkit.ErrCode(t, body) != "ErrUnavailable" {
		t.Errorf("unusable directory: got %d %s, want 503", status, body)
	}

	s = newCSISetup(t)
	s.lio.Fail = "create_lun"
	if status, _ := s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody); status != http.StatusInternalServerError || len(s.images(t)) != 0 {
		t.Errorf("storage object refused: got %d, images %v, want 500 and no image left", status, s.images(t))
	}

	s = newCSISetup(t)
	s.lio.Fail = "create_target"
	if status, _ := s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody); status != http.StatusInternalServerError {
		t.Errorf("target refused: got %d, want 500", status)
	}
	if status, body := s.as(t, http.MethodGet, "volumes/"+csiVolume, ""); status != http.StatusOK || !strings.Contains(body, `"initiators":[]`) {
		t.Errorf("half-made volume: got %d %s", status, body)
	}
	s.lio.Fail = ""
	if status, body := s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody); status != http.StatusOK || s.lio.Ops[len(s.lio.Ops)-1] != "create_target" {
		t.Errorf("repeat must complete the volume: got %d %s, sent %v", status, body, s.lio.Ops)
	}
}

// TestCSIGetVolume checks the answers for a missing volume and a bad name.
func TestCSIGetVolume(t *testing.T) {
	s := newCSISetup(t)
	if status, body := s.as(t, http.MethodGet, "volumes/"+csiVolume, ""); status != http.StatusNotFound || testkit.ErrCode(t, body) != "ErrNotFound" {
		t.Errorf("missing: got %d %s", status, body)
	}
	if status, _ := s.as(t, http.MethodGet, "volumes/vm1", ""); status != http.StatusBadRequest {
		t.Errorf("a LUN of Drive must stay out of reach: got %d", status)
	}
}

// TestCSIInitiators checks that a host is allowed and withdrawn once, whatever the repeats.
func TestCSIInitiators(t *testing.T) {
	s := newCSISetup(t)
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	path := "volumes/" + csiVolume + "/initiators/" + csiNode
	for i := 0; i < 2; i++ {
		status, body := s.as(t, http.MethodPut, path, "")
		if status != http.StatusOK || !strings.Contains(body, `"initiators":["`+csiNode+`"]`) || len(s.lio.Ops) != 3 {
			t.Fatalf("allow %d: got %d %s, sent %v", i, status, body, s.lio.Ops)
		}
	}
	want := map[string]any{"iqn": csiTarget, "initiators": []map[string]string{{"iqn": csiNode, "tag": "linux"}}}
	if !cmp.Equal(s.lio.Params, want) {
		t.Errorf("update_target %v\nwant %v", s.lio.Params, want)
	}
	s.as(t, http.MethodPut, "volumes/"+csiVolume+"/initiators/"+csiOther, "")
	s.connect(t, csiNode)
	if _, body := s.as(t, http.MethodGet, "volumes/"+csiVolume, ""); !strings.Contains(body, `"activeInitiators":["`+csiNode+`"]`) {
		t.Errorf("the connected host is missing: %s", body)
	}
	for i := 0; i < 2; i++ {
		status, body := s.as(t, http.MethodDelete, path, "")
		if status != http.StatusOK || !strings.Contains(body, `"initiators":["`+csiOther+`"]`) || len(s.lio.Ops) != 5 {
			t.Fatalf("withdraw %d: got %d %s, sent %v", i, status, body, s.lio.Ops)
		}
	}
}

// TestCSIInitiatorRefusals checks the hosts and volumes that are refused.
func TestCSIInitiatorRefusals(t *testing.T) {
	s := newCSISetup(t)
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	cases := map[string]struct {
		path   string
		status int
	}{
		"not an IQN":        {"volumes/" + csiVolume + "/initiators/worker-0", http.StatusBadRequest},
		"the target itself": {"volumes/" + csiVolume + "/initiators/" + csiTarget, http.StatusBadRequest},
		"bad volume name":   {"volumes/vm1/initiators/" + csiNode, http.StatusBadRequest},
		"unknown volume":    {"volumes/pvc-missing/initiators/" + csiNode, http.StatusNotFound},
	}
	for name, c := range cases {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			if status, body := s.as(t, method, c.path, ""); status != c.status || len(s.lio.Ops) != 2 {
				t.Errorf("%s %s: got %d %s, sent %v, want %d and no change", name, method, status, body, s.lio.Ops, c.status)
			}
		}
	}
	s.lio.Fail = "update_target"
	if status, _ := s.as(t, http.MethodPut, "volumes/"+csiVolume+"/initiators/"+csiNode, ""); status != http.StatusInternalServerError {
		t.Errorf("LIO refusal: got %d, want 500", status)
	}
}

// TestCSIDeleteVolume checks the refusal while a host is connected, then the removal of target, storage object and image.
func TestCSIDeleteVolume(t *testing.T) {
	s := newCSISetup(t)
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	s.as(t, http.MethodPut, "volumes/"+csiVolume+"/initiators/"+csiNode, "")
	s.connect(t, csiNode)
	status, body := s.as(t, http.MethodDelete, "volumes/"+csiVolume, "")
	if status != http.StatusConflict || !strings.Contains(body, csiNode) || len(s.images(t)) != 1 {
		t.Fatalf("in use: got %d %s, images %v, want 409 naming the host", status, body, s.images(t))
	}
	testkit.Put(t, filepath.Join(s.lio.Root, "iscsi", csiTarget, lio.PortalGroup, "acls", csiNode, "info"), lio.NoSessionPrefix)
	if status, body = s.as(t, http.MethodDelete, "volumes/"+csiVolume, ""); status != http.StatusOK || body != "{}" {
		t.Fatalf("delete: got %d %s", status, body)
	}
	if got := s.lio.Ops[len(s.lio.Ops)-2:]; !cmp.Equal(got, []string{"delete_target", "delete_lun"}) || len(s.images(t)) != 0 {
		t.Errorf("sent %v, images %v, want target then storage object removed and no image", got, s.images(t))
	}
	if status, body = s.as(t, http.MethodDelete, "volumes/"+csiVolume, ""); status != http.StatusNotFound || testkit.ErrCode(t, body) != "ErrNotFound" {
		t.Errorf("repeat: got %d %s, want 404", status, body)
	}
	if status, _ = s.as(t, http.MethodDelete, "volumes/vm1", ""); status != http.StatusBadRequest {
		t.Errorf("a LUN of Drive must stay out of reach: got %d", status)
	}
}

// TestCSIDeleteHalfMadeVolume checks that a volume without target, or without storage object, is removed too.
func TestCSIDeleteHalfMadeVolume(t *testing.T) {
	s := newCSISetup(t)
	s.lio.Fail = "create_target"
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	if status, body := s.as(t, http.MethodDelete, "volumes/"+csiVolume, ""); status != http.StatusOK || len(s.images(t)) != 0 {
		t.Errorf("without target: got %d %s, images %v", status, body, s.images(t))
	}

	s = newCSISetup(t)
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	s.lio.Fail = "delete_lun"
	if status, _ := s.as(t, http.MethodDelete, "volumes/"+csiVolume, ""); status != http.StatusInternalServerError {
		t.Errorf("storage object kept by LIO: got %d, want 500", status)
	}
	s.lio.Fail = "delete_target"
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	if status, _ := s.as(t, http.MethodDelete, "volumes/"+csiVolume, ""); status != http.StatusInternalServerError || len(s.images(t)) != 1 {
		t.Errorf("target kept by LIO: got %d, images %v, want 500 and the image kept", status, s.images(t))
	}
}

// TestCSIAnswers500WhenStateIsUnreadable checks that a broken LIO tree is never taken for "no volume".
func TestCSIAnswers500WhenStateIsUnreadable(t *testing.T) {
	s := newCSISetup(t)
	if err := os.RemoveAll(filepath.Join(s.lio.Root, "iscsi")); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{http.MethodGet, "volumes/" + csiVolume}, {http.MethodPut, "volumes/" + csiVolume}, {http.MethodDelete, "volumes/" + csiVolume},
		{http.MethodPut, "volumes/" + csiVolume + "/initiators/" + csiNode},
	} {
		if status, body := s.as(t, c[0], c[1], volumeBody); status != http.StatusInternalServerError {
			t.Errorf("%s %s: got %d %s, want 500", c[0], c[1], status, body)
		}
	}
}

// TestCSIRefusesBrokenJSON checks that a body that is not JSON changes nothing.
func TestCSIRefusesBrokenJSON(t *testing.T) {
	s := newCSISetup(t)
	if status, _ := s.as(t, http.MethodPut, "volumes/"+csiVolume, `{"sizeBytes":`); status != http.StatusBadRequest || len(s.lio.Ops) != 0 {
		t.Errorf("broken JSON: got %d, sent %v, want 400 and nothing sent", status, s.lio.Ops)
	}
}

// TestLoadToken checks the token files the service refuses to start with.
func TestLoadToken(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if token, err := LoadToken(write("good", csiToken+"\n", 0o600)); err != nil || string(token) != csiToken {
		t.Errorf("good file: %q %v", token, err)
	}
	for name, path := range map[string]string{
		"missing":          filepath.Join(dir, "missing"),
		"readable by all":  write("open", csiToken, 0o644),
		"too short":        write("short", "abc", 0o600),
		"with a space":     write("space", strings.Repeat("a b", 12), 0o600),
		"unreadable (dir)": dir,
	} {
		if _, err := LoadToken(path); err == nil {
			t.Errorf("%s: LoadToken returned no error", name)
		}
	}
}

// TestCSIWatch checks that a watched change of the driver is seen before it
// runs, and told applied only when it was.
func TestCSIWatch(t *testing.T) {
	s := newCSISetup(t)
	var seen []string
	api := API{LIO: s.store, Watch: func() func() {
		seen = append(seen, "before")
		return func() { seen = append(seen, "applied") }
	}}
	for _, fail := range []bool{false, true} {
		handler := api.handle(func(context.Context, *http.Request, json.RawMessage) (any, error) {
			if fail {
				return nil, web.Conflict("volume in use")
			}
			return struct{}{}, nil
		})
		handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/volumes/v", strings.NewReader(`{}`)))
	}
	if got := strings.Join(seen, ", "); got != "before, applied, before" {
		t.Errorf("got %s, want the second change, refused, never told applied", got)
	}
}
