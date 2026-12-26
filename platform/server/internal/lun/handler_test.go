package lun

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// TestListLUNs checks the document the Drive UI receives for the LUN table.
func TestListLUNs(t *testing.T) {
	h := readOnly(t, testkit.FakeLIO(t))
	status, body := testkit.Call(t, h, http.MethodGet, "/api/v2/iscsi/luns", "", nil)
	want := `{"luns":[{"id":"` + testkit.Serial + `","name":"vm1","storagePoolId":"` + testkit.Pool + `",` +
		`"quota":0.001048576,"backstoreUsage":0,"provisionType":"thin","dataSync":"standard",` +
		`"compressionLevel":"disabled","hostGroupIds":["` + hostgroup.ID(testkit.Target) + `"],"activeHostInitiators":[]}]}`
	if status != http.StatusOK || body != want {
		t.Errorf("got %d\n%s\nwant 200\n%s", status, body, want)
	}
}

// TestToLUNReportsThickCachedAndInUse checks the derived fields of a LUN.
func TestToLUNReportsThickCachedAndInUse(t *testing.T) {
	b := lio.Backstore{Name: "vm1", Serial: testkit.Serial, SizeBytes: 10, UsedBytes: 10, WriteCache: true}
	targets := []lio.Target{
		{IQN: testkit.Target, Backstores: []string{"vm1"}, Initiators: []lio.Initiator{{IQN: testkit.Host, Active: true}}},
		{IQN: "iqn.other:x", Backstores: []string{"vm2"}, Initiators: []lio.Initiator{{IQN: "iqn.other:host", Active: true}}},
	}
	lun := Describe(b, targets, testkit.Pool)
	if lun.ProvisionType != "thick" || lun.DataSync != "disabled" {
		t.Errorf("got %s/%s, want thick/disabled", lun.ProvisionType, lun.DataSync)
	}
	if !reflect.DeepEqual(lun.ActiveHostInitiators, []string{testkit.Host}) || len(lun.HostGroupIDs) != 1 {
		t.Errorf("unexpected mapping %+v", lun)
	}
}

// TestCreateLUN checks the image, the change sent to LIO, the answer and the line of the journal.
func TestCreateLUN(t *testing.T) {
	s := newSetup(t)
	body := strings.Replace(lunBody, `"hostGroupIds":[]`, `"hostGroupIds":["`+hostgroup.ID(testkit.Target)+`"]`, 1)
	status, answer := s.send(t, http.MethodPost, "luns", body, nil)
	if status != http.StatusOK {
		t.Fatalf("got %d %s, want 200", status, answer)
	}
	var lun LUN
	if err := json.Unmarshal([]byte(answer), &lun); err != nil {
		t.Fatal(err)
	}
	if lun.ID != "serial-db1" || lun.Name != "db1" || lun.Quota != 1 || lun.ProvisionType != "thin" || lun.DataSync != "disabled" {
		t.Errorf("unexpected answer %s", answer)
	}
	if !reflect.DeepEqual(lun.HostGroupIDs, []string{hostgroup.ID(testkit.Target)}) {
		t.Errorf("LUN not mapped: %s", answer)
	}
	file := filepath.Join(s.lunDir, "db1.img")
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 1e9 || info.Mode().Perm() != 0o600 || info.Sys().(*syscall.Stat_t).Blocks != 0 {
		t.Errorf("image size %d mode %o blocks %d, want sparse 1e9 bytes mode 600", info.Size(), info.Mode().Perm(), info.Sys().(*syscall.Stat_t).Blocks)
	}
	want := map[string]any{"name": "db1", "file": file, "size": int64(1e9), "write_back": true, "targets": []string{testkit.Target}}
	if !reflect.DeepEqual(s.lio.Ops, []string{"create_lun"}) || !reflect.DeepEqual(s.lio.Params, want) {
		t.Errorf("sent %v %v\nwant create_lun %v", s.lio.Ops, s.lio.Params, want)
	}
	if logged := s.journal.String(); !strings.Contains(logged, "level=INFO msg=applied method=POST path=/api/v2/iscsi/luns user="+testkit.User) || strings.Contains(logged, "db1") {
		t.Errorf("the journal must name the change and its user, without the body: %s", logged)
	}
}

// TestCreateLUNRefusals checks that a bad request changes nothing.
func TestCreateLUNRefusals(t *testing.T) {
	cases := []struct {
		name, old, replacement string
		status                 int
	}{
		{"bad name", `"name":"db1"`, `"name":"../etc"`, http.StatusBadRequest},
		{"name type", `"name":"db1"`, `"name":5`, http.StatusBadRequest},
		{"existing name", `"name":"db1"`, `"name":"vm1"`, http.StatusConflict},
		{"other pool", testkit.Pool, "other-pool", http.StatusBadRequest},
		{"provisioning", `"thin"`, `"zvol"`, http.StatusBadRequest},
		{"sync", `"disabled"`, `"always"`, http.StatusBadRequest},
		{"too small", `"quota":1`, `"quota":0.5`, http.StatusBadRequest},
		{"too large", `"quota":1`, `"quota":900000`, http.StatusBadRequest},
		{"unknown host group", `"hostGroupIds":[]`, `"hostGroupIds":["nope"]`, http.StatusBadRequest},
	}
	for _, c := range cases {
		s := newSetup(t)
		status, answer := s.send(t, http.MethodPost, "luns", strings.Replace(lunBody, c.old, c.replacement, 1), nil)
		if status != c.status {
			t.Errorf("%s: got %d %s, want %d", c.name, status, answer, c.status)
		}
		if len(s.lio.Ops) != 0 || len(s.images(t)) != 0 {
			t.Errorf("%s: refused request changed something: %v %v", c.name, s.lio.Ops, s.images(t))
		}
	}
}

// TestCreateLUNNeedsAUsableDirectory checks the refusal when the LUN volume is not ready.
func TestCreateLUNNeedsAUsableDirectory(t *testing.T) {
	s := newSetup(t)
	s.volume.check = func(dir string) error { return errors.New("LUN directory is not mounted") }
	status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil)
	if status != http.StatusServiceUnavailable || testkit.ErrCode(t, answer) != "ErrUnavailable" {
		t.Errorf("got %d %s, want 503 ErrUnavailable", status, answer)
	}
}

// TestCreateLUNLeavesNoImageOnFailure checks the clean-up when LIO refuses, and the refusal of an existing image.
func TestCreateLUNLeavesNoImageOnFailure(t *testing.T) {
	s := newSetup(t)
	s.lio.Fail = "create_lun"
	status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil)
	if status != http.StatusInternalServerError || len(s.images(t)) != 0 {
		t.Errorf("got %d %s with images %v, want 500 and none", status, answer, s.images(t))
	}
	s.lio.Fail = ""
	testkit.Put(t, filepath.Join(s.lunDir, "db1.img"), "someone else's data")
	status, _ = s.send(t, http.MethodPost, "luns", lunBody, nil)
	raw, _ := os.ReadFile(filepath.Join(s.lunDir, "db1.img"))
	if status != http.StatusConflict || !strings.Contains(string(raw), "someone else") {
		t.Errorf("got %d, existing image now %q, want 409 and the image untouched", status, raw)
	}
}

// TestCreateLUNKeepsImageStillUsedByLIO checks that a failed creation never removes an image LIO still holds.
func TestCreateLUNKeepsImageStillUsedByLIO(t *testing.T) {
	s := newSetup(t)
	s.lio.FailAfter = "create_lun"
	status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil)
	if status != http.StatusInternalServerError || !reflect.DeepEqual(s.images(t), []string{"db1.img"}) {
		t.Errorf("got %d %s with images %v, want 500 and the image kept", status, answer, s.images(t))
	}
	os.RemoveAll(filepath.Join(s.lio.Root, "core", "fileio_9", "db1", "wwn"))
	s.luns.DiscardImage(filepath.Join(s.lunDir, "db1.img"))
	if !reflect.DeepEqual(s.images(t), []string{"db1.img"}) {
		t.Errorf("image removed while the LIO state was unreadable: %v", s.images(t))
	}
}

// TestUpdateLUN checks that a LUN moves to the host groups asked for.
func TestUpdateLUN(t *testing.T) {
	s := newSetup(t)
	s.addTarget(t, groupTarget)
	lab := hostgroup.ID(groupTarget)
	status, answer := s.send(t, http.MethodPatch, "luns/"+testkit.Serial, `{"hostGroupIds":["`+lab+`","`+lab+`"]}`, nil)
	if status != http.StatusOK || !strings.Contains(answer, `"hostGroupIds":["`+lab+`"]`) {
		t.Fatalf("got %d %s", status, answer)
	}
	if want := map[string]any{"name": "vm1", "targets": []string{groupTarget}}; !reflect.DeepEqual(s.lio.Params, want) {
		t.Errorf("sent %v, want %v", s.lio.Params, want)
	}
}

// TestUpdateLUNRefusals checks that what is fixed at creation cannot be patched.
func TestUpdateLUNRefusals(t *testing.T) {
	s := newSetup(t)
	cases := []struct {
		name, path, body string
		want             int
	}{
		{"unknown LUN", "luns/nope", `{"hostGroupIds":[]}`, http.StatusNotFound},
		{"wrong type", "luns/" + testkit.Serial, `{"hostGroupIds":"all"}`, http.StatusBadRequest},
		{"rename", "luns/" + testkit.Serial, `{"name":"other"}`, http.StatusBadRequest},
		{"resize", "luns/" + testkit.Serial, `{"quota":20}`, http.StatusBadRequest},
		{"provisioning", "luns/" + testkit.Serial, `{"provisionType":"thick"}`, http.StatusBadRequest},
		{"sync", "luns/" + testkit.Serial, `{"dataSync":"disabled"}`, http.StatusBadRequest},
		{"unknown group", "luns/" + testkit.Serial, `{"hostGroupIds":["nope"]}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		if status, answer := s.send(t, http.MethodPatch, c.path, c.body, nil); status != c.want {
			t.Errorf("%s: got %d %s, want %d", c.name, status, answer, c.want)
		}
	}
	if len(s.lio.Ops) != 0 {
		t.Errorf("a refused patch reached LIO: %v", s.lio.Ops)
	}
}

// TestDeleteLUN checks removal of a LUN and its image, and every refusal.
func TestDeleteLUN(t *testing.T) {
	s := newSetup(t)
	if status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	if status, _ := s.send(t, http.MethodDelete, "luns/unknown", "", nil); status != http.StatusNotFound {
		t.Errorf("unknown LUN: got %d, want 404", status)
	}
	if status, answer := s.send(t, http.MethodDelete, "luns/"+testkit.Serial, "", nil); status != http.StatusConflict || !strings.Contains(answer, "outside") {
		t.Errorf("image outside the LUN directory: got %d %s, want 409", status, answer)
	}
	status, answer := s.send(t, http.MethodDelete, "luns/serial-db1", "", nil)
	if status != http.StatusOK || answer != "{}" || len(s.images(t)) != 0 {
		t.Errorf("got %d %s with images %v, want 200 {} and none", status, answer, s.images(t))
	}
	if !reflect.DeepEqual(s.lio.Ops, []string{"create_lun", "delete_lun"}) {
		t.Errorf("sent %v", s.lio.Ops)
	}
	if !reflect.DeepEqual(s.snapshots.removed, []string{"db1"}) || !reflect.DeepEqual(s.snapshots.dropped, []string{"serial-db1"}) {
		t.Errorf("snapshots removed for %v, schedule dropped for %v, want db1 and its identifier", s.snapshots.removed, s.snapshots.dropped)
	}
}

// TestDeleteLUNWithItsSnapshots checks that a LUN whose snapshot is held is
// kept whole, and that what remains after a failure is told.
func TestDeleteLUNWithItsSnapshots(t *testing.T) {
	s := newSetup(t)
	if status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	s.snapshots.held = web.Conflict("a snapshot of db1 is held")
	if status, answer := s.send(t, http.MethodDelete, "luns/serial-db1", "", nil); status != http.StatusConflict || len(s.images(t)) != 1 || len(s.lio.Ops) != 1 {
		t.Errorf("held snapshot: got %d %s, images %v, sent %v, want 409 and nothing removed", status, answer, s.images(t), s.lio.Ops)
	}
	s.snapshots.held, s.snapshots.removeErr = nil, errors.New("snapshot directory busy")
	if status, _ := s.send(t, http.MethodDelete, "luns/serial-db1", "", nil); status != http.StatusInternalServerError || !strings.Contains(s.journal.String(), "its image and snapshots remain") {
		t.Errorf("snapshots left: got %d, journal %s, want 500 telling what remains", status, s.journal.String())
	}
}

// TestDeleteLUNWhoseScheduleRemains checks that a schedule that cannot be
// forgotten is told, once the LUN is gone.
func TestDeleteLUNWhoseScheduleRemains(t *testing.T) {
	s := newSetup(t)
	if status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	s.snapshots.dropErr = errors.New("schedules unreadable")
	if status, _ := s.send(t, http.MethodDelete, "luns/serial-db1", "", nil); status != http.StatusInternalServerError || len(s.images(t)) != 0 || !strings.Contains(s.journal.String(), "its snapshot schedule remains") {
		t.Errorf("got %d, images %v, journal %s, want 500, no image and the schedule named", status, s.images(t), s.journal.String())
	}
}

// TestDeleteRefusedWhileInUse checks that nothing with an open session is removed.
func TestDeleteRefusedWhileInUse(t *testing.T) {
	s := newSetup(t)
	body := strings.Replace(lunBody, `"hostGroupIds":[]`, `"hostGroupIds":["`+hostgroup.ID(testkit.Target)+`"]`, 1)
	if status, answer := s.send(t, http.MethodPost, "luns", body, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	testkit.Put(t, filepath.Join(s.lio.Root, "iscsi", testkit.Target, lio.PortalGroup, "acls", testkit.Host, "info"), "InitiatorName: "+testkit.Host)
	status, answer := s.send(t, http.MethodDelete, "luns/serial-db1", "", nil)
	if status != http.StatusConflict || !strings.Contains(answer, testkit.Host) {
		t.Errorf("got %d %s, want 409 naming the host", status, answer)
	}
	if len(s.lio.Ops) != 1 || len(s.images(t)) != 1 {
		t.Errorf("something in use was removed: %v %v", s.lio.Ops, s.images(t))
	}
}

// TestUpdateLUNWithNothingToChange checks that unchanged or ignored fields do not reach LIO.
func TestUpdateLUNWithNothingToChange(t *testing.T) {
	s := newSetup(t)
	body := `{"compressionLevel":"default","recordSize":"64K","name":"vm1","provisionType":"thin","dataSync":"standard"}`
	if status, answer := s.send(t, http.MethodPatch, "luns/"+testkit.Serial, body, nil); status != http.StatusOK {
		t.Errorf("got %d %s, want 200", status, answer)
	}
	if len(s.lio.Ops) != 0 {
		t.Errorf("nothing had to change, sent %v", s.lio.Ops)
	}
}

// TestUpdateLUNRefusedWhileInUse checks that a LUN is not taken from a host group whose host is connected.
func TestUpdateLUNRefusedWhileInUse(t *testing.T) {
	s := newSetup(t)
	s.lio.Connect()
	status, answer := s.send(t, http.MethodPatch, "luns/"+testkit.Serial, `{"hostGroupIds":[]}`, nil)
	if status != http.StatusConflict || !strings.Contains(answer, testkit.Host) || len(s.lio.Ops) != 0 {
		t.Errorf("got %d %s, sent %v, want 409 naming the host and no change", status, answer, s.lio.Ops)
	}
}
