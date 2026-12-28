package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// TestChangesGate checks that a change runs alone, for an allowed caller
// only, and that the journal keeps the changes that were applied.
func TestChangesGate(t *testing.T) {
	journal := testkit.CaptureJournal(t)
	var lock sync.Mutex
	var ran int
	gate := web.Changes{Roles: []string{"owner"}, Lock: &lock}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /things/{id}", gate.Handle(func(_ context.Context, id string, body json.RawMessage) (any, error) {
		ran++
		if lock.TryLock() {
			t.Error("the change ran without the lock")
		}
		if id == "taken" {
			return nil, web.Conflict("thing %s is in use", id)
		}
		return map[string]string{"id": id, "body": string(body)}, nil
	}))
	status, answer := testkit.Call(t, mux, http.MethodPost, "/things/a1", `{"n":1}`, nil)
	if status != http.StatusOK || answer != `{"body":"{\"n\":1}","id":"a1"}` || journal.Applied() != 1 {
		t.Errorf("allowed change: got %d %s, %d applied", status, answer, journal.Applied())
	}
	if !strings.Contains(journal.String(), "method=POST path=/things/a1 user="+testkit.User) {
		t.Errorf("the journal must tell who changed what: %s", journal.String())
	}
	if status, _ := testkit.Call(t, mux, http.MethodPost, "/things/a1", `{}`, map[string]string{"X-UserRole": "viewer"}); status != http.StatusForbidden {
		t.Errorf("other role: got %d, want 403", status)
	}
	if status, _ := testkit.Call(t, mux, http.MethodPost, "/things/a1", `{}`, map[string]string{"X-Provided-Csrf-Token": "guess"}); status != http.StatusForbidden {
		t.Errorf("wrong CSRF token: got %d, want 403", status)
	}
	if status, _ := testkit.Call(t, mux, http.MethodPost, "/things/a1", `{"n":`, nil); status != http.StatusBadRequest {
		t.Errorf("broken body: got %d, want 400", status)
	}
	if ran != 1 {
		t.Errorf("the change ran %d times, want only for the allowed call", ran)
	}
	status, answer = testkit.Call(t, mux, http.MethodPost, "/things/taken", `{}`, nil)
	if status != http.StatusConflict || !strings.Contains(answer, "thing taken is in use") || journal.Applied() != 1 {
		t.Errorf("refused change: got %d %s, %d applied, want 409 and no new line", status, answer, journal.Applied())
	}
	if !lock.TryLock() {
		t.Error("the lock is still held after the changes")
	}
}

// TestChangesWatch checks that a watched change is seen before it runs, and
// told applied only when it was.
func TestChangesWatch(t *testing.T) {
	testkit.CaptureJournal(t)
	var lock sync.Mutex
	var seen []string
	gate := web.Changes{Roles: []string{"owner"}, Lock: &lock, Watch: func(req *http.Request) func() {
		seen = append(seen, "before "+req.PathValue("id"))
		return func() { seen = append(seen, "applied "+req.PathValue("id")) }
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /things/{id}", gate.Handle(func(_ context.Context, id string, _ json.RawMessage) (any, error) {
		seen = append(seen, "change "+id)
		if id == "taken" {
			return nil, web.Conflict("thing %s is in use", id)
		}
		return struct{}{}, nil
	}))
	testkit.Call(t, mux, http.MethodPost, "/things/a1", `{}`, nil)
	testkit.Call(t, mux, http.MethodPost, "/things/taken", `{}`, nil)
	testkit.Call(t, mux, http.MethodPost, "/things/a2", `{}`, map[string]string{"X-UserRole": "viewer"})
	want := "before a1, change a1, applied a1, before taken, change taken"
	if got := strings.Join(seen, ", "); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}
