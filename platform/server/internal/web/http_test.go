package web_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// call sends one request to the handler and returns the status and the body.
func call(handler http.Handler, method, body string, headers map[string]string) (int, string) {
	req := httptest.NewRequest(method, web.DrivePrefix+"luns", strings.NewReader(body))
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

// TestCallsNeedAUserAndARole checks the two checks every route sits behind,
// and what a call that passes them and that nothing serves is answered.
func TestCallsNeedAUserAndARole(t *testing.T) {
	journal := testkit.CaptureJournal(t)
	handler := web.RequireUser(web.RequireRole([]string{"owner"}, http.HandlerFunc(web.NotImplemented)))
	owner := map[string]string{"X-UserId": testkit.User, "X-UserRole": "owner", "X-Token": "secret-session-token"}
	cases := []struct {
		name, method string
		headers      map[string]string
		status       int
		code         string
	}{
		{"no user", http.MethodGet, map[string]string{"X-UserRole": "owner"}, http.StatusForbidden, "ErrForbidden"},
		{"other role", http.MethodGet, map[string]string{"X-UserId": testkit.User, "X-UserRole": "viewer"}, http.StatusForbidden, "ErrForbidden"},
		{"no role", http.MethodGet, map[string]string{"X-UserId": testkit.User}, http.StatusForbidden, "ErrForbidden"},
		{"method", http.MethodPut, owner, http.StatusMethodNotAllowed, "ErrMethodNotAllowed"},
		{"unknown call", http.MethodPost, owner, http.StatusNotImplemented, "ErrNotImplemented"},
	}
	for _, c := range cases {
		status, body := call(handler, c.method, `{"name":"vm2"}`, c.headers)
		if status != c.status || testkit.ErrCode(t, body) != c.code {
			t.Errorf("%s: got %d %s, want %d %s", c.name, status, body, c.status, c.code)
		}
	}
	logged := journal.String()
	if strings.Count(logged, `msg="unknown call"`) != 1 || !strings.Contains(logged, `level=INFO msg="unknown call" method=POST path=/api/v2/iscsi/luns`) {
		t.Errorf("the journal must name the unknown call alone: %s", logged)
	}
	if strings.Count(logged, `level=INFO msg="refused: the role may not read"`) != 2 {
		t.Errorf("the journal must name the two refused roles: %s", logged)
	}
	for _, private := range []string{"vm2", "secret-session-token", testkit.User} {
		if strings.Contains(logged, private) {
			t.Errorf("%q was logged: %s", private, logged)
		}
	}
}

// TestReadJSONBody checks the bodies the service takes, and the status it answers to the others.
func TestReadJSONBody(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		kept       bool
	}{
		{"empty", "", http.StatusOK, false},
		{"JSON", `{"name":"vm2"}`, http.StatusOK, true},
		{"not JSON", `{"name":`, http.StatusBadRequest, false},
		{"too large", `"` + strings.Repeat("a", web.MaxBodyBytes) + `"`, http.StatusRequestEntityTooLarge, false},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodPost, web.DrivePrefix+"luns", strings.NewReader(c.body))
		body, status, err := web.ReadJSONBody(httptest.NewRecorder(), req)
		if status != c.status || (err == nil) != (c.status == http.StatusOK) || (body != nil) != c.kept {
			t.Errorf("%s: got %d, %v, body kept %t", c.name, status, err, body != nil)
		}
	}
}

// TestDecodeBody checks that a body of the wrong shape is a 400 and not a failure of the service.
func TestDecodeBody(t *testing.T) {
	type patch struct{ Name *string }
	in, err := web.DecodeBody[patch](json.RawMessage(`{"name":"db1"}`))
	if err != nil || in.Name == nil || *in.Name != "db1" {
		t.Errorf("got %+v, %v", in, err)
	}
	var refused *web.Refusal
	if _, err := web.DecodeBody[patch](json.RawMessage(`{"name":7}`)); !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
		t.Errorf("a number for a name: got %v, want a 400", err)
	}
}

// TestRespondError checks that a refusal is answered as it is, and that
// another failure is a 500 whose cause stays in the journal.
func TestRespondError(t *testing.T) {
	journal := testkit.CaptureJournal(t)
	req := httptest.NewRequest(http.MethodPost, web.DrivePrefix+"luns", nil)
	answers := map[string]struct {
		err    error
		status int
		code   string
	}{
		"bad request": {web.BadRequest("size %d is not a size", -1), http.StatusBadRequest, "ErrBadRequest"},
		"conflict":    {web.Conflict("the LUN is in use"), http.StatusConflict, "ErrConflict"},
		"not found":   {web.NotFound("LUN"), http.StatusNotFound, "ErrNotFound"},
		"failure":     {errors.New("disk /dev/sda is gone"), http.StatusInternalServerError, "ErrInternal"},
	}
	for name, a := range answers {
		rec := httptest.NewRecorder()
		web.RespondError(rec, req, a.err)
		body := rec.Body.String()
		if rec.Code != a.status || testkit.ErrCode(t, body) != a.code || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s: got %d %s", name, rec.Code, body)
		}
		if strings.Contains(body, "/dev/sda") {
			t.Errorf("%s: the cause of a failure was answered: %s", name, body)
		}
	}
	if logged := journal.String(); !strings.Contains(logged, `level=ERROR msg="request failed" what="apply the change" err="disk /dev/sda is gone"`) || strings.Count(logged, "level=INFO msg=refused method=POST") != 3 {
		t.Errorf("journal: %s", logged)
	}
}

// TestAuthorizeChange checks who may change something: an allowed role with the CSRF token of its session.
func TestAuthorizeChange(t *testing.T) {
	journal := testkit.CaptureJournal(t)
	cases := []struct {
		name, role, expected, provided string
		allowed                        bool
	}{
		{"owner with its token", "owner", "csrf-abc", "csrf-abc", true},
		{"other role", "viewer", "csrf-abc", "csrf-abc", false},
		{"no CSRF sent", "owner", "csrf-abc", "", false},
		{"wrong CSRF", "owner", "csrf-abc", "guess", false},
		{"no CSRF to match", "owner", "", "", false},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodPost, web.DrivePrefix+"luns", nil)
		req.Header.Set("X-UserRole", c.role)
		req.Header.Set("X-Expected-Csrf-Token", c.expected)
		req.Header.Set("X-Provided-Csrf-Token", c.provided)
		err := web.AuthorizeChange(req, []string{"owner"})
		var refused *web.Refusal
		if c.allowed != (err == nil) || (err != nil && (!errors.As(err, &refused) || refused.Status != http.StatusForbidden)) {
			t.Errorf("%s: got %v", c.name, err)
		}
	}
	if logged := journal.String(); strings.Count(logged, `level=WARN msg="CSRF check failed"`) != 3 || strings.Contains(logged, "csrf-abc") || strings.Contains(logged, "guess") {
		t.Errorf("the journal must name the three failed checks without a token: %s", logged)
	}
}

// TestClip checks that a value a caller sent is cut by characters, never in the middle of one.
func TestClip(t *testing.T) {
	for value, want := range map[string]string{"": "", "abc": "abc", "abcdef": "abcd", "étés d'or": "étés"} {
		if got := web.Clip(value, 4); got != want {
			t.Errorf("%q: got %q, want %q", value, got, want)
		}
	}
}
