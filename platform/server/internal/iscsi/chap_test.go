package iscsi

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	chapSecret = "s3cret-s3cret-42"
	chapOn     = `{"enabled":true,"username":"kube","secret":"` + chapSecret + `"}`
)

// chapPath is the CHAP call of the host group of the fake tree.
func chapPath() string { return "ext/host-groups/" + hostGroupID(testkit.Target) + "/chap" }

// setCHAP applies the change to the fake tree as LIO shows it afterwards.
func (f *fakeChanger) setCHAP(params map[string]any) {
	tpg := filepath.Join(f.root, "iscsi", params["iqn"].(string), lio.PortalGroup)
	required, user := "0", lio.UnsetAuth
	if params["enabled"].(bool) {
		required, user = "1", params["userid"].(string)
	}
	testkit.Put(f.t, filepath.Join(tpg, "attrib", "authentication"), required)
	testkit.Put(f.t, filepath.Join(tpg, "auth", "userid"), user)
}

// TestGetCHAP checks the setting read from LIO, and the answer for an unknown group.
func TestGetCHAP(t *testing.T) {
	root := testkit.FakeLIO(t)
	srv, _ := testServer(t, root, oneNIC)
	status, body := do(t, srv, http.MethodGet, web.APIPrefix+chapPath(), "", testkit.User)
	if status != http.StatusOK || body != `{"enabled":false,"username":""}` {
		t.Errorf("CHAP off: got %d %s", status, body)
	}
	tpg := filepath.Join(root, "iscsi", testkit.Target, lio.PortalGroup)
	testkit.Put(t, filepath.Join(tpg, "attrib", "authentication"), "1")
	testkit.Put(t, filepath.Join(tpg, "auth", "userid"), "kube")
	status, body = do(t, srv, http.MethodGet, web.APIPrefix+chapPath(), "", testkit.User)
	if status != http.StatusOK || body != `{"enabled":true,"username":"kube"}` {
		t.Errorf("CHAP on: got %d %s", status, body)
	}
	status, body = do(t, srv, http.MethodGet, web.APIPrefix+"ext/host-groups/0000000000000000/chap", "", testkit.User)
	if status != http.StatusNotFound || testkit.ErrCode(t, body) != "ErrNotFound" {
		t.Errorf("unknown group: got %d %s", status, body)
	}
}

// TestGetCHAPAnswers500WhenStateIsUnreadable checks that a broken LIO tree is not shown as "CHAP off".
func TestGetCHAPAnswers500WhenStateIsUnreadable(t *testing.T) {
	for _, missing := range []string{filepath.Join("attrib", "authentication"), filepath.Join("auth", "userid")} {
		root := testkit.FakeLIO(t)
		if err := os.Remove(filepath.Join(root, "iscsi", testkit.Target, lio.PortalGroup, missing)); err != nil {
			t.Fatal(err)
		}
		srv, _ := testServer(t, root, oneNIC)
		if status, body := do(t, srv, http.MethodGet, web.APIPrefix+chapPath(), "", testkit.User); status != http.StatusInternalServerError {
			t.Errorf("%s missing: got %d %s, want 500", missing, status, body)
		}
	}
}

// TestSetCHAP checks the change sent to LIO, the answer, and that the secret stays out of the journal.
func TestSetCHAP(t *testing.T) {
	s := newWriteSetup(t)
	status, body := s.send(t, http.MethodPatch, chapPath(), chapOn, nil)
	if status != http.StatusOK || body != `{"enabled":true,"username":"kube"}` {
		t.Fatalf("enable: got %d %s", status, body)
	}
	want := map[string]any{"iqn": testkit.Target, "enabled": true, "userid": "kube", "password": chapSecret}
	if !reflect.DeepEqual(s.lio.ops, []string{"set_chap"}) || !reflect.DeepEqual(s.lio.params, want) {
		t.Errorf("sent %v %v, want set_chap %v", s.lio.ops, s.lio.params, want)
	}
	logged := s.journal.String()
	if strings.Contains(logged, chapSecret) || !strings.Contains(logged, "level=INFO msg=applied method=PATCH path="+web.APIPrefix+chapPath()+" user="+testkit.User) {
		t.Errorf("the journal must name the change and its user, and never hold the secret: %s", logged)
	}

	status, body = s.send(t, http.MethodPatch, chapPath(), `{"enabled":false,"username":"ignored","secret":"ignored"}`, nil)
	if status != http.StatusOK || body != `{"enabled":false,"username":""}` {
		t.Fatalf("disable: got %d %s", status, body)
	}
	if want := map[string]any{"iqn": testkit.Target, "enabled": false}; !reflect.DeepEqual(s.lio.params, want) {
		t.Errorf("sent %v, want %v", s.lio.params, want)
	}
}

// TestSetCHAPRefusals checks what is refused before LIO is touched, without repeating the secret.
func TestSetCHAPRefusals(t *testing.T) {
	cases := map[string]struct {
		path, body string
		status     int
	}{
		"not JSON object": {chapPath(), `[]`, http.StatusBadRequest},
		"wrong type":      {chapPath(), `{"enabled":"yes","secret":"` + chapSecret + `"}`, http.StatusBadRequest},
		"no user":         {chapPath(), `{"enabled":true,"username":"","secret":"` + chapSecret + `"}`, http.StatusBadRequest},
		"user with space": {chapPath(), `{"enabled":true,"username":"a b","secret":"` + chapSecret + `"}`, http.StatusBadRequest},
		"reserved user":   {chapPath(), `{"enabled":true,"username":"NULL","secret":"` + chapSecret + `"}`, http.StatusBadRequest},
		"short secret":    {chapPath(), `{"enabled":true,"username":"kube","secret":"short-one"}`, http.StatusBadRequest},
		"long secret":     {chapPath(), `{"enabled":true,"username":"kube","secret":"` + strings.Repeat("a", 33) + `"}`, http.StatusBadRequest},
		"quoted secret":   {chapPath(), `{"enabled":true,"username":"kube","secret":"with'quote-inside"}`, http.StatusBadRequest},
		"unknown group":   {"ext/host-groups/0000000000000000/chap", chapOn, http.StatusNotFound},
	}
	for name, c := range cases {
		s := newWriteSetup(t)
		status, body := s.send(t, http.MethodPatch, c.path, c.body, nil)
		if status != c.status || len(s.lio.ops) != 0 {
			t.Errorf("%s: got %d %s, sent %v, want %d and nothing sent", name, status, body, s.lio.ops, c.status)
		}
		if strings.Contains(body, chapSecret) || strings.Contains(s.journal.String(), chapSecret) {
			t.Errorf("%s: the secret leaked: answer %s, journal %s", name, body, s.journal.String())
		}
	}
}

// TestSetCHAPNeedsRoleAndCSRFToken checks that the CHAP change is guarded like every other change.
func TestSetCHAPNeedsRoleAndCSRFToken(t *testing.T) {
	for name, headers := range map[string]map[string]string{"other role": {"X-UserRole": "viewer"}, "wrong CSRF": {"X-Provided-Csrf-Token": "guess"}} {
		s := newWriteSetup(t)
		status, body := s.send(t, http.MethodPatch, chapPath(), chapOn, headers)
		if status != http.StatusForbidden || len(s.lio.ops) != 0 || s.journal.Applied() != 0 {
			t.Errorf("%s: got %d %s, sent %v, want 403 and nothing sent", name, status, body, s.lio.ops)
		}
	}
}

// TestSetCHAPFailuresAreNotHidden checks the 500 answer when LIO refuses the change.
func TestSetCHAPFailuresAreNotHidden(t *testing.T) {
	s := newWriteSetup(t)
	s.lio.fail = "set_chap"
	if status, body := s.send(t, http.MethodPatch, chapPath(), chapOn, nil); status != http.StatusInternalServerError || strings.Contains(body, chapSecret) {
		t.Errorf("got %d %s, want 500 without the secret", status, body)
	}
}

// TestReadOnlyServiceNeverLogsTheSecret checks that a read-only service refuses CHAP without logging its secret.
func TestReadOnlyServiceNeverLogsTheSecret(t *testing.T) {
	srv, logged := testServer(t, testkit.FakeLIO(t), oneNIC)
	status, body := do(t, srv, http.MethodPatch, web.APIPrefix+chapPath(), chapOn, testkit.User)
	if status != http.StatusNotImplemented || testkit.ErrCode(t, body) != "ErrNotImplemented" || strings.Contains(logged.String(), chapSecret) {
		t.Errorf("got %d %s, journal %q, want 501 and no secret logged", status, body, logged.String())
	}
}
