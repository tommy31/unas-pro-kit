package iscsi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unas-kitd/internal/testkit"
	"unas-kitd/internal/unifi"
)

const (
	testOwner   = "945b8465-0000-4000-8000-000000000001"
	testOwnerID = "9549f534-0000-4000-8000-000000000002"
)

// fakeUniFiOS stands for the Alarm Manager and for UniFi OS: it keeps the
// calls it gets, and answers as they do.
type fakeUniFiOS struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []string
	status int
	users  string
}

// newFakeUniFiOS starts a UniFi OS with one owner and one admin.
func newFakeUniFiOS(t *testing.T) *fakeUniFiOS {
	t.Helper()
	f := &fakeUniFiOS{status: http.StatusOK}
	f.users = `[{"id":"other","sso_uuid":"sso-other","isOwner":false},{"id":"` + testOwner + `","sso_uuid":"` + testOwnerID + `","isOwner":true}]`
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		f.mu.Lock()
		f.calls = append(f.calls, req.Method+" "+req.URL.Path+" "+req.Header.Get("X-Source")+" "+string(body))
		status, users := f.status, f.users
		f.mu.Unlock()
		if req.Method == http.MethodGet && len(body) > 0 {
			status = http.StatusInternalServerError
		}
		w.WriteHeader(status)
		if req.URL.Path == "/api/users" {
			io.WriteString(w, users)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// answer sets the status of the next answers.
func (f *fakeUniFiOS) answer(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// asked returns the calls whose text holds part, and forgets all of them.
func (f *fakeUniFiOS) asked(part string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := []string{}
	for _, call := range f.calls {
		if strings.Contains(call, part) {
			found = append(found, call)
		}
	}
	f.calls = nil
	return found
}

// testNotifier returns a notifier that talks to this UniFi OS.
func testNotifier(t *testing.T, f *fakeUniFiOS) *unifi.Notifier {
	t.Helper()
	n, err := unifi.NewNotifier(f.srv.URL, f.srv.URL, "127.0.0.1:16090", filepath.Join(t.TempDir(), unifi.MarkerFile))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestDeclareAlarms checks that the kit gives its triggers at every start,
// and creates the alarms of the owner the first time only.
func TestDeclareAlarms(t *testing.T) {
	testkit.CaptureJournal(t)
	f := newFakeUniFiOS(t)
	n := testNotifier(t, f)
	n.Run(context.Background())
	calls := f.asked("")
	if len(calls) != 2+len(unifi.Triggers) || !strings.HasPrefix(calls[0], "POST /api/v1/alarms/manifest unas-kit ") {
		t.Fatalf("first start: %d calls %v, want the manifest, the users and one alarm per trigger", len(calls), calls)
	}
	for _, want := range []string{`"url":"http://127.0.0.1:16090/alarms/notify"`, `"value":"` + n.Token + `"`, `"const":"lun.backup.failed"`, `"title":"LUN Volume Full"`} {
		if !strings.Contains(calls[0], want) {
			t.Errorf("manifest without %s: %s", want, calls[0])
		}
	}
	if !strings.HasPrefix(calls[2], "POST /api/v1/alarms drive ") || !strings.Contains(calls[2], `"id":"unas-kit:lun.backup.failed"`) || !strings.Contains(calls[2], `"receivers":["`+testOwner+`"]`) || !strings.Contains(calls[2], `"id":"unas-kit:notify"`) {
		t.Errorf("first alarm: %s, want it among the alarms of Drive, with the trigger and the owner as receiver", calls[2])
	}
	n.Run(context.Background())
	if calls := f.asked(""); len(calls) != 1 || !strings.Contains(calls[0], "/alarms/manifest") {
		t.Errorf("second start: %v, want the manifest alone", calls)
	}
}

// TestDeclareAlarmsFailures checks that nothing is marked as done while the
// Alarm Manager refuses, names no owner, or the service stops.
func TestDeclareAlarmsFailures(t *testing.T) {
	testkit.CaptureJournal(t)
	f := newFakeUniFiOS(t)
	n := testNotifier(t, f)
	f.mu.Lock()
	f.users = `[{"id":"other","sso_uuid":"sso-other","isOwner":false}]`
	f.mu.Unlock()
	if err := n.Declare(context.Background()); err == nil || !strings.Contains(err.Error(), "no owner") {
		t.Errorf("without owner: got %v, want a refusal", err)
	}
	f.answer(http.StatusInternalServerError)
	if err := n.Declare(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("refused manifest: got %v, want the status", err)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	n.Run(stopped)
	if _, err := os.Stat(n.Marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("marker after failures: %v, want none", err)
	}
}

// TestRaiseAlarm checks the event the Alarm Manager gets, and that a service
// without notifier or with a deaf Alarm Manager goes on.
func TestRaiseAlarm(t *testing.T) {
	journal := testkit.CaptureJournal(t)
	var none *unifi.Notifier
	none.Raise(unifi.BackupFailed, "ignored")
	f := newFakeUniFiOS(t)
	n := testNotifier(t, f)
	n.Raise(unifi.BackupFailed, "The backup task Nightly of db1 failed: disk gone")
	n.Pending.Wait()
	want := `POST /api/v1/alarms/events unas-kit [{"id":"lun.backup.failed","title":"LUN Backup Failed","body":"The backup task Nightly of db1 failed: disk gone"}]`
	if calls := f.asked(""); len(calls) != 1 || calls[0] != want {
		t.Errorf("got %v, want %s", calls, want)
	}
	f.answer(http.StatusInternalServerError)
	n.Raise(unifi.VolumeFull, "full")
	n.Pending.Wait()
	if logged := journal.String(); !strings.Contains(logged, "WARNING alarm lun.volume.full not sent to UniFi OS") {
		t.Errorf("a refused event must be logged: %s", logged)
	}
}

// TestNotifyPushesToReceivers checks that the callback of an alarm sends a
// push to the receivers who take them, and to nobody without the token.
func TestNotifyPushesToReceivers(t *testing.T) {
	f := newFakeUniFiOS(t)
	s := newWriteSetup(t)
	s.wr.alarms = testNotifier(t, f)
	srv := httptest.NewServer(newServer("127.0.0.1:0", s.wr.read, s.wr).Handler)
	defer srv.Close()
	notice := `{"alarm_id":"a1","events":[{"id":"lun.backup.failed","title":"LUN Backup Failed","body":"Nightly failed"}],"receivers":[{"user_id":"` + testOwner + `","push":true,"email":false},{"user_id":"other","push":false,"email":true}]}`
	send := func(token, body string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+unifi.NotifyPath, strings.NewReader(body))
		req.Header.Set(unifi.TokenHeader, token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if status := send("wrong", notice); status != http.StatusForbidden || len(f.asked("")) != 0 {
		t.Errorf("wrong token: got %d, want 403 and no call", status)
	}
	if status := send(s.wr.alarms.Token, "not json"); status != http.StatusBadRequest {
		t.Errorf("bad notice: got %d, want 400", status)
	}
	if status := send(s.wr.alarms.Token, notice); status != http.StatusOK {
		t.Fatalf("notice: got %d, want 200", status)
	}
	want := `POST /api/cloud/notification unas-kit {"app":"network","message":{"attributes":{},"body":"Nightly failed","sound":"default","title":"LUN Backup Failed","type":"notification"},"ssoIds":["` + testOwnerID + `"]}`
	if pushes := f.asked("/cloud/notification"); len(pushes) != 1 || pushes[0] != want {
		t.Errorf("got %v, want %s", pushes, want)
	}
	nobody := strings.Replace(notice, `"push":true`, `"push":false`, 1)
	if status := send(s.wr.alarms.Token, nobody); status != http.StatusOK || len(f.asked("/cloud/notification")) != 0 {
		t.Errorf("no receiver of pushes: got %d, want 200 and no push", status)
	}
	f.answer(http.StatusBadGateway)
	if status := send(s.wr.alarms.Token, notice); status != http.StatusInternalServerError {
		t.Errorf("UniFi OS down: got %d, want 500", status)
	}
}
