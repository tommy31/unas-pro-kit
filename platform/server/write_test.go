package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	csrfToken   = "csrf-abc"
	lunBody     = `{"name":"db1","storagePoolId":"` + testPool + `","quota":1,"provisionType":"thin","dataSync":"disabled","recordSize":"64K","compressionLevel":"default","hostGroupIds":[]}`
	groupBody   = `{"name":"Lab","targetIqn":"iqn.2026-12.lan.unas:lab","lunIds":["` + testSerial + `"],"interfaces":[{"interfaceName":"enp0s2"}],"hostInitiators":[{"iqn":"iqn.2026-12.lan.lab:h1","os":"linux"}],"enabled":true}`
	groupTarget = "iqn.2026-12.lan.unas:lab"
)

// fakeChanger stands in for the rtslib helper: it applies each change to the
// fake configfs tree, so that the service reads back what it asked for.
type fakeChanger struct {
	t         *testing.T
	root      string
	fail      string
	failAfter string
	ops       []string
	params    map[string]any
}

// apply records the change, fails if asked to, else updates the fake tree.
func (f *fakeChanger) apply(_ context.Context, op string, params map[string]any) error {
	f.ops, f.params = append(f.ops, op), params
	if op == f.fail {
		return errors.New("rtslib refused")
	}
	switch op {
	case "create_lun":
		name := params["name"].(string)
		store := filepath.Join(f.root, "core", "fileio_9", name)
		put(f.t, filepath.Join(store, "udev_path"), params["file"].(string))
		put(f.t, filepath.Join(store, "wwn", "vpd_unit_serial"), serialPrefix+"serial-"+name)
		put(f.t, filepath.Join(store, "attrib", "emulate_write_cache"), "1")
		for _, iqn := range params["targets"].([]string) {
			link := filepath.Join(f.root, "iscsi", iqn, portalGroup, "lun", "lun_"+name, name)
			put(f.t, filepath.Join(filepath.Dir(link), "alua_tg_pt_gp"), "")
			if err := os.Symlink("../../../../../../target/core/fileio_9/"+name, link); err != nil {
				f.t.Fatal(err)
			}
		}
	case "delete_lun":
		os.RemoveAll(filepath.Join(f.root, "core", "fileio_9", params["name"].(string)))
	case "create_target":
		tpg := filepath.Join(f.root, "iscsi", params["iqn"].(string), portalGroup)
		put(f.t, filepath.Join(tpg, "enable"), "1")
		put(f.t, filepath.Join(tpg, "param", "TargetAlias"), params["alias"].(string))
		put(f.t, filepath.Join(tpg, "attrib", "authentication"), "0")
		put(f.t, filepath.Join(tpg, "auth", "userid"), unsetAuth)
		for _, dir := range []string{"acls", filepath.Join("np", "0.0.0.0:3260")} {
			if err := os.MkdirAll(filepath.Join(tpg, dir), 0o755); err != nil {
				f.t.Fatal(err)
			}
		}
	case "delete_target":
		os.RemoveAll(filepath.Join(f.root, "iscsi", params["iqn"].(string)))
	case "update_target":
		f.updateTarget(params)
	case "update_lun":
		f.updateLUN(params)
	case "set_chap":
		f.setCHAP(params)
	}
	if op == f.failAfter {
		return errors.New("change applied but helper failed")
	}
	return nil
}

// writeSetup is a service with writes enabled over a fake LIO tree.
type writeSetup struct {
	srv     *httptest.Server
	lio     *fakeChanger
	lunDir  string
	journal *journal
	wr      *writer
}

// newWriteSetup starts a service that accepts changes from the owner role.
func newWriteSetup(t *testing.T) writeSetup {
	t.Helper()
	root := fakeLIO(t)
	s := writeSetup{lio: &fakeChanger{t: t, root: root}, lunDir: t.TempDir(), journal: captureJournal(t)}
	read := api{readRoles: []string{"owner"}, lio: lioReader{root: root}, poolID: testPool, nics: oneNIC, extents: fileExtents}
	s.wr = &writer{
		read: read, lio: s.lio, now: fixedNow, lunDir: s.lunDir, roles: []string{"owner"},
		checkDir: func(string) error { return nil }, clone: copyStart, overwrite: copyOver, free: freeBytes, capacity: totalBytes,
	}
	s.srv = httptest.NewServer(newServer("127.0.0.1:0", read, s.wr).Handler)
	t.Cleanup(s.srv.Close)
	return s
}

// send sends a change as the owner with a valid CSRF token, unless headers say otherwise.
func (s writeSetup) send(t *testing.T, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.srv.URL+apiPrefix+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]string{"X-UserId": testUser, "X-UserRole": "owner", "X-Expected-Csrf-Token": csrfToken, "X-Provided-Csrf-Token": csrfToken}
	for key, value := range headers {
		all[key] = value
	}
	for key, value := range all {
		req.Header.Set(key, value)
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

// images lists the files left in the LUN directory.
func (s writeSetup) images(t *testing.T) []string {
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

// TestCreateLUN checks the image, the change sent to LIO, the answer and the line of the journal.
func TestCreateLUN(t *testing.T) {
	s := newWriteSetup(t)
	body := strings.Replace(lunBody, `"hostGroupIds":[]`, `"hostGroupIds":["`+hostGroupID(testTarget)+`"]`, 1)
	status, answer := s.send(t, http.MethodPost, "luns", body, nil)
	if status != http.StatusOK {
		t.Fatalf("got %d %s, want 200", status, answer)
	}
	var lun lunJSON
	if err := json.Unmarshal([]byte(answer), &lun); err != nil {
		t.Fatal(err)
	}
	if lun.ID != "serial-db1" || lun.Name != "db1" || lun.Quota != 1 || lun.ProvisionType != "thin" || lun.DataSync != "disabled" {
		t.Errorf("unexpected answer %s", answer)
	}
	if !reflect.DeepEqual(lun.HostGroupIDs, []string{hostGroupID(testTarget)}) {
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
	want := map[string]any{"name": "db1", "file": file, "size": int64(1e9), "write_back": true, "targets": []string{testTarget}}
	if !reflect.DeepEqual(s.lio.ops, []string{"create_lun"}) || !reflect.DeepEqual(s.lio.params, want) {
		t.Errorf("sent %v %v\nwant create_lun %v", s.lio.ops, s.lio.params, want)
	}
	if logged := s.journal.String(); !strings.Contains(logged, `INFO applied POST /api/v2/iscsi/luns user="`+testUser+`"`) || strings.Contains(logged, "db1") {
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
		{"other pool", testPool, "other-pool", http.StatusBadRequest},
		{"provisioning", `"thin"`, `"zvol"`, http.StatusBadRequest},
		{"sync", `"disabled"`, `"always"`, http.StatusBadRequest},
		{"too small", `"quota":1`, `"quota":0.5`, http.StatusBadRequest},
		{"too large", `"quota":1`, `"quota":900000`, http.StatusBadRequest},
		{"unknown host group", `"hostGroupIds":[]`, `"hostGroupIds":["nope"]`, http.StatusBadRequest},
	}
	for _, c := range cases {
		s := newWriteSetup(t)
		status, answer := s.send(t, http.MethodPost, "luns", strings.Replace(lunBody, c.old, c.replacement, 1), nil)
		if status != c.status {
			t.Errorf("%s: got %d %s, want %d", c.name, status, answer, c.status)
		}
		if len(s.lio.ops) != 0 || len(s.images(t)) != 0 {
			t.Errorf("%s: refused request changed something: %v %v", c.name, s.lio.ops, s.images(t))
		}
	}
}

// TestCreateLUNNeedsAUsableDirectory checks the refusal when the LUN volume is not ready.
func TestCreateLUNNeedsAUsableDirectory(t *testing.T) {
	s := newWriteSetup(t)
	s.wr.checkDir = func(dir string) error { return errors.New("LUN directory is not mounted") }
	status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil)
	if status != http.StatusServiceUnavailable || errCode(t, answer) != "ErrUnavailable" {
		t.Errorf("got %d %s, want 503 ErrUnavailable", status, answer)
	}
}

// TestCreateLUNLeavesNoImageOnFailure checks the clean-up when LIO refuses, and the refusal of an existing image.
func TestCreateLUNLeavesNoImageOnFailure(t *testing.T) {
	s := newWriteSetup(t)
	s.lio.fail = "create_lun"
	status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil)
	if status != http.StatusInternalServerError || len(s.images(t)) != 0 {
		t.Errorf("got %d %s with images %v, want 500 and none", status, answer, s.images(t))
	}
	s.lio.fail = ""
	put(t, filepath.Join(s.lunDir, "db1.img"), "someone else's data")
	status, _ = s.send(t, http.MethodPost, "luns", lunBody, nil)
	raw, _ := os.ReadFile(filepath.Join(s.lunDir, "db1.img"))
	if status != http.StatusConflict || !strings.Contains(string(raw), "someone else") {
		t.Errorf("got %d, existing image now %q, want 409 and the image untouched", status, raw)
	}
}

// TestCreateLUNKeepsImageStillUsedByLIO checks that a failed creation never removes an image LIO still holds.
func TestCreateLUNKeepsImageStillUsedByLIO(t *testing.T) {
	s := newWriteSetup(t)
	s.lio.failAfter = "create_lun"
	status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil)
	if status != http.StatusInternalServerError || !reflect.DeepEqual(s.images(t), []string{"db1.img"}) {
		t.Errorf("got %d %s with images %v, want 500 and the image kept", status, answer, s.images(t))
	}
	os.RemoveAll(filepath.Join(s.lio.root, "core", "fileio_9", "db1", "wwn"))
	s.wr.discardImage(filepath.Join(s.lunDir, "db1.img"))
	if !reflect.DeepEqual(s.images(t), []string{"db1.img"}) {
		t.Errorf("image removed while the LIO state was unreadable: %v", s.images(t))
	}
}

// TestCreateImageThick checks that a thick image has all its blocks allocated.
func TestCreateImageThick(t *testing.T) {
	file := filepath.Join(t.TempDir(), "thick.img")
	if err := createImage(file, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if used := info.Sys().(*syscall.Stat_t).Blocks * 512; info.Size() != 1<<20 || used < 1<<20 {
		t.Errorf("size %d, allocated %d, want both at least 1 MiB", info.Size(), used)
	}
	if err := createImage(filepath.Join(file, "x.img"), 1, false); err == nil {
		t.Error("image created under a file")
	}
}

// TestDeleteLUN checks removal of a LUN and its image, and every refusal.
func TestDeleteLUN(t *testing.T) {
	s := newWriteSetup(t)
	if status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	if status, _ := s.send(t, http.MethodDelete, "luns/unknown", "", nil); status != http.StatusNotFound {
		t.Errorf("unknown LUN: got %d, want 404", status)
	}
	if status, answer := s.send(t, http.MethodDelete, "luns/"+testSerial, "", nil); status != http.StatusConflict || !strings.Contains(answer, "outside") {
		t.Errorf("image outside the LUN directory: got %d %s, want 409", status, answer)
	}
	status, answer := s.send(t, http.MethodDelete, "luns/serial-db1", "", nil)
	if status != http.StatusOK || answer != "{}" || len(s.images(t)) != 0 {
		t.Errorf("got %d %s with images %v, want 200 {} and none", status, answer, s.images(t))
	}
	if !reflect.DeepEqual(s.lio.ops, []string{"create_lun", "delete_lun"}) {
		t.Errorf("sent %v", s.lio.ops)
	}
}

// TestDeleteRefusedWhileInUse checks that nothing with an open session is removed.
func TestDeleteRefusedWhileInUse(t *testing.T) {
	s := newWriteSetup(t)
	body := strings.Replace(lunBody, `"hostGroupIds":[]`, `"hostGroupIds":["`+hostGroupID(testTarget)+`"]`, 1)
	if status, answer := s.send(t, http.MethodPost, "luns", body, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	put(t, filepath.Join(s.lio.root, "iscsi", testTarget, portalGroup, "acls", testHost, "info"), "InitiatorName: "+testHost)
	for _, path := range []string{"luns/serial-db1", "host-groups/" + hostGroupID(testTarget)} {
		status, answer := s.send(t, http.MethodDelete, path, "", nil)
		if status != http.StatusConflict || !strings.Contains(answer, testHost) {
			t.Errorf("%s: got %d %s, want 409 naming the host", path, status, answer)
		}
	}
	if len(s.lio.ops) != 1 || len(s.images(t)) != 1 {
		t.Errorf("something in use was removed: %v %v", s.lio.ops, s.images(t))
	}
}

// TestCreateHostGroup checks the change sent to LIO and the answer.
func TestCreateHostGroup(t *testing.T) {
	s := newWriteSetup(t)
	status, answer := s.send(t, http.MethodPost, "host-groups", groupBody, nil)
	if status != http.StatusOK || !strings.Contains(answer, `"id":"`+hostGroupID(groupTarget)+`","name":"Lab","targetIqn":"`+groupTarget+`"`) {
		t.Fatalf("got %d %s", status, answer)
	}
	want := map[string]any{
		"iqn": groupTarget, "alias": "Lab", "enabled": true, "backstores": []string{"vm1"},
		"initiators": []map[string]string{{"iqn": "iqn.2026-12.lan.lab:h1", "tag": "linux"}},
	}
	if !reflect.DeepEqual(s.lio.ops, []string{"create_target"}) || !reflect.DeepEqual(s.lio.params, want) {
		t.Errorf("sent %v %v\nwant create_target %v", s.lio.ops, s.lio.params, want)
	}
}

// TestCreateHostGroupRefusals checks that a bad request reaches LIO in no case.
func TestCreateHostGroupRefusals(t *testing.T) {
	host := `{"iqn":"iqn.2026-12.lan.lab:h1","os":"linux"}`
	cases := []struct {
		name, old, replacement string
		status                 int
	}{
		{"bad name", `"name":"Lab"`, `"name":"<script>"`, http.StatusBadRequest},
		{"name type", `"name":"Lab"`, `"name":[]`, http.StatusBadRequest},
		{"existing name", `"name":"Lab"`, `"name":"VM hosts"`, http.StatusConflict},
		{"bad target IQN", groupTarget, "IQN.Bad", http.StatusBadRequest},
		{"existing target", groupTarget, testTarget, http.StatusConflict},
		{"no interface", `{"interfaceName":"enp0s2"}`, ``, http.StatusBadRequest},
		{"bad host IQN", "iqn.2026-12.lan.lab:h1", "h1; reboot", http.StatusBadRequest},
		{"host twice", host, host + "," + host, http.StatusBadRequest},
		{"host is the target", "iqn.2026-12.lan.lab:h1", groupTarget, http.StatusBadRequest},
		{"bad system", `"os":"linux"`, `"os":"beos"`, http.StatusBadRequest},
		{"unknown LUN", testSerial, "nope", http.StatusBadRequest},
	}
	for _, c := range cases {
		s := newWriteSetup(t)
		status, answer := s.send(t, http.MethodPost, "host-groups", strings.Replace(groupBody, c.old, c.replacement, 1), nil)
		if status != c.status || len(s.lio.ops) != 0 {
			t.Errorf("%s: got %d %s, sent %v, want %d and nothing sent", c.name, status, answer, s.lio.ops, c.status)
		}
	}
}

// TestDeleteHostGroup checks removal of a target and the unknown identifier.
func TestDeleteHostGroup(t *testing.T) {
	s := newWriteSetup(t)
	if status, _ := s.send(t, http.MethodDelete, "host-groups/unknown", "", nil); status != http.StatusNotFound {
		t.Errorf("unknown host group: got %d, want 404", status)
	}
	status, answer := s.send(t, http.MethodDelete, "host-groups/"+hostGroupID(testTarget), "", nil)
	if status != http.StatusOK || answer != "{}" {
		t.Errorf("got %d %s, want 200 {}", status, answer)
	}
	want := map[string]any{"iqn": testTarget}
	if !reflect.DeepEqual(s.lio.ops, []string{"delete_target"}) || !reflect.DeepEqual(s.lio.params, want) {
		t.Errorf("sent %v %v", s.lio.ops, s.lio.params)
	}
}

// TestChangesNeedRoleAndCSRFToken checks who may change LIO.
func TestChangesNeedRoleAndCSRFToken(t *testing.T) {
	cases := map[string]map[string]string{
		"other role":       {"X-UserRole": "viewer"},
		"no CSRF sent":     {"X-Provided-Csrf-Token": ""},
		"wrong CSRF":       {"X-Provided-Csrf-Token": "guess"},
		"no CSRF to match": {"X-Expected-Csrf-Token": "", "X-Provided-Csrf-Token": ""},
	}
	for name, headers := range cases {
		s := newWriteSetup(t)
		status, answer := s.send(t, http.MethodPost, "luns", lunBody, headers)
		if status != http.StatusForbidden || len(s.lio.ops) != 0 || s.journal.applied() != 0 {
			t.Errorf("%s: got %d %s, sent %v, want 403 and nothing sent", name, status, answer, s.lio.ops)
		}
	}
}

// TestFailuresAreNotHidden checks the 500 answers of each change when LIO or the body fails.
func TestFailuresAreNotHidden(t *testing.T) {
	cases := []struct{ name, method, path, body, fail string }{
		{"target refused", http.MethodPost, "host-groups", groupBody, "create_target"},
		{"target removal refused", http.MethodDelete, "host-groups/" + hostGroupID(testTarget), "", "delete_target"},
		{"target change refused", http.MethodPatch, "host-groups/" + hostGroupID(testTarget), `{"enabled":false}`, "update_target"},
		{"LUN change refused", http.MethodPatch, "luns/" + testSerial, `{"hostGroupIds":[]}`, "update_lun"},
	}
	for _, c := range cases {
		s := newWriteSetup(t)
		s.lio.fail = c.fail
		if status, answer := s.send(t, c.method, c.path, c.body, nil); status != http.StatusInternalServerError {
			t.Errorf("%s: got %d %s, want 500", c.name, status, answer)
		}
	}
	s := newWriteSetup(t)
	if status, _ := s.send(t, http.MethodPost, "luns", `{"name":`, nil); status != http.StatusBadRequest {
		t.Errorf("invalid JSON: got %d, want 400", status)
	}
	os.RemoveAll(filepath.Join(s.lio.root, "iscsi"))
	for _, c := range cases {
		if status, _ := s.send(t, c.method, c.path, c.body, nil); status != http.StatusInternalServerError {
			t.Errorf("%s without LIO state: got %d, want 500", c.name, status)
		}
	}
	for _, path := range []string{"luns", "luns/x"} {
		method := map[string]string{"luns": http.MethodPost, "luns/x": http.MethodDelete}[path]
		if status, _ := s.send(t, method, path, lunBody, nil); status != http.StatusInternalServerError {
			t.Errorf("%s %s without LIO state: got %d, want 500", method, path, status)
		}
	}
}

// TestUnknownCallsAreRefusedByAWritingService checks that a call outside the API is refused, and named in the journal without its body.
func TestUnknownCallsAreRefusedByAWritingService(t *testing.T) {
	s := newWriteSetup(t)
	status, _ := s.send(t, http.MethodPost, "luns/"+testSerial+"/snapshots", `{"name":"s1"}`, nil)
	if logged := s.journal.String(); status != http.StatusNotImplemented || !strings.Contains(logged, "INFO unknown call POST") || strings.Contains(logged, "s1") {
		t.Errorf("got %d, journal %s, want 501 and the call named without its body", status, logged)
	}
}

// TestHelperApply checks what the script receives and how its failure is reported.
func TestHelperApply(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "lio_apply.py")
	ok := filepath.Join(dir, "ok")
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(ok, []byte("#!/bin/sh\ncat > \"$4.in\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("#!/bin/sh\necho 'SyntaxWarning: noise' >&2\necho 'RTSLibError: boom' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (helper{python: ok, script: script}).apply(context.Background(), "delete_lun", map[string]any{"name": "vm1"}); err != nil {
		t.Fatal(err)
	}
	sent, err := os.ReadFile(script + ".in")
	if err != nil || string(sent) != `{"op":"delete_lun","params":{"name":"vm1"}}` {
		t.Errorf("script received %q (%v)", sent, err)
	}
	err = helper{python: bad, script: script}.apply(context.Background(), "delete_lun", nil)
	if err == nil || !strings.HasSuffix(err.Error(), "RTSLibError: boom") {
		t.Errorf("got %v, want the last line of the script", err)
	}
	if err := (helper{python: ok, script: script}).apply(context.Background(), "x", map[string]any{"bad": make(chan int)}); err == nil {
		t.Error("unencodable change was sent")
	}
}

// TestCheckLUNDirRefusesUnusableDirectories checks the directories no image may be written to.
func TestCheckLUNDirRefusesUnusableDirectories(t *testing.T) {
	for _, dir := range []string{t.TempDir(), filepath.Join(t.TempDir(), "missing"), "/proc"} {
		if err := checkLUNDir(dir); err == nil {
			t.Errorf("checkLUNDir(%s) accepted it", dir)
		}
	}
	if _, err := freeBytes(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("free space of a missing directory was read")
	}
}

// TestRunWithWritesChecksItsSettings checks the settings needed once writes are enabled.
func TestRunWithWritesChecksItsSettings(t *testing.T) {
	file := filepath.Join(t.TempDir(), "lio_apply.py")
	put(t, file, "")
	base := validSettings(t)
	base.writeRoles, base.lunDir, base.helper = "owner", t.TempDir(), file
	for name, breakSettings := range map[string]func(s *settings){
		"no LUN directory": func(s *settings) { s.lunDir = file },
		"no helper":        func(s *settings) { s.helper = s.lunDir },
	} {
		s := base
		breakSettings(&s)
		if err := run(context.Background(), s); err == nil {
			t.Errorf("%s: run returned no error", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, base) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run with writes: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop after cancel")
	}
}
