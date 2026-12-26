package unifi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi/unifitest"
)

// TestDeclareAlarms checks that the kit gives its triggers at every start,
// and creates the alarms of the owner the first time only.
func TestDeclareAlarms(t *testing.T) {
	testkit.CaptureJournal(t)
	f := unifitest.NewUniFiOS(t)
	n := unifitest.Notifier(t, f)
	n.Run(context.Background())
	calls := f.Asked("")
	if len(calls) != 2+len(unifi.Triggers) || !strings.HasPrefix(calls[0], "POST /api/v1/alarms/manifest unas-kit ") {
		t.Fatalf("first start: %d calls %v, want the manifest, the users and one alarm per trigger", len(calls), calls)
	}
	for _, want := range []string{`"url":"http://127.0.0.1:16090/alarms/notify"`, `"value":"` + n.Token + `"`, `"const":"lun.backup.failed"`, `"title":"LUN Volume Full"`} {
		if !strings.Contains(calls[0], want) {
			t.Errorf("manifest without %s: %s", want, calls[0])
		}
	}
	if !strings.HasPrefix(calls[2], "POST /api/v1/alarms drive ") || !strings.Contains(calls[2], `"id":"unas-kit:lun.backup.failed"`) || !strings.Contains(calls[2], `"receivers":["`+unifitest.Owner+`"]`) || !strings.Contains(calls[2], `"id":"unas-kit:notify"`) {
		t.Errorf("first alarm: %s, want it among the alarms of Drive, with the trigger and the owner as receiver", calls[2])
	}
	n.Run(context.Background())
	if calls := f.Asked(""); len(calls) != 1 || !strings.Contains(calls[0], "/alarms/manifest") {
		t.Errorf("second start: %v, want the manifest alone", calls)
	}
}

// TestDeclareAlarmsFailures checks that nothing is marked as done while the
// Alarm Manager refuses, names no owner, or the service stops.
func TestDeclareAlarmsFailures(t *testing.T) {
	testkit.CaptureJournal(t)
	f := unifitest.NewUniFiOS(t)
	n := unifitest.Notifier(t, f)
	f.SetUsers(`[{"id":"other","sso_uuid":"sso-other","isOwner":false}]`)
	if err := n.Declare(context.Background()); err == nil || !strings.Contains(err.Error(), "no owner") {
		t.Errorf("without owner: got %v, want a refusal", err)
	}
	f.Answer(http.StatusInternalServerError)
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
	f := unifitest.NewUniFiOS(t)
	n := unifitest.Notifier(t, f)
	n.Raise(unifi.BackupFailed, "The backup task Nightly of db1 failed: disk gone")
	n.Pending.Wait()
	want := `POST /api/v1/alarms/events unas-kit [{"id":"lun.backup.failed","title":"LUN Backup Failed","body":"The backup task Nightly of db1 failed: disk gone"}]`
	if calls := f.Asked(""); len(calls) != 1 || calls[0] != want {
		t.Errorf("got %v, want %s", calls, want)
	}
	f.Answer(http.StatusInternalServerError)
	n.Raise(unifi.VolumeFull, "full")
	n.Pending.Wait()
	if logged := journal.String(); !strings.Contains(logged, `level=WARN msg="alarm not sent to UniFi OS" alarm=lun.volume.full`) {
		t.Errorf("a refused event must be logged: %s", logged)
	}
}

// TestNotifyPushesToReceivers checks that the callback of an alarm sends a
// push to the receivers who take them, and to nobody without the token.
func TestNotifyPushesToReceivers(t *testing.T) {
	f := unifitest.NewUniFiOS(t)
	n := unifitest.Notifier(t, f)
	mux := http.NewServeMux()
	mux.HandleFunc(unifi.NotifyPath, n.Notify)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	notice := `{"alarm_id":"a1","events":[{"id":"lun.backup.failed","title":"LUN Backup Failed","body":"Nightly failed"}],"receivers":[{"user_id":"` + unifitest.Owner + `","push":true,"email":false},{"user_id":"other","push":false,"email":true}]}`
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
	if status := send("wrong", notice); status != http.StatusForbidden || len(f.Asked("")) != 0 {
		t.Errorf("wrong token: got %d, want 403 and no call", status)
	}
	if status := send(n.Token, "not json"); status != http.StatusBadRequest {
		t.Errorf("bad notice: got %d, want 400", status)
	}
	if status := send(n.Token, notice); status != http.StatusOK {
		t.Fatalf("notice: got %d, want 200", status)
	}
	want := `POST /api/cloud/notification unas-kit {"app":"network","message":{"attributes":{},"body":"Nightly failed","sound":"default","title":"LUN Backup Failed","type":"notification"},"ssoIds":["` + unifitest.OwnerID + `"]}`
	if pushes := f.Asked("/cloud/notification"); len(pushes) != 1 || pushes[0] != want {
		t.Errorf("got %v, want %s", pushes, want)
	}
	nobody := strings.Replace(notice, `"push":true`, `"push":false`, 1)
	if status := send(n.Token, nobody); status != http.StatusOK || len(f.Asked("/cloud/notification")) != 0 {
		t.Errorf("no receiver of pushes: got %d, want 200 and no push", status)
	}
	f.Answer(http.StatusBadGateway)
	if status := send(n.Token, notice); status != http.StatusInternalServerError {
		t.Errorf("UniFi OS down: got %d, want 500", status)
	}
}

// TestDeclareAlarmOfANewTrigger checks that a kit that adds a trigger
// creates its alarm alone, and leaves the alarms the owner may have deleted.
func TestDeclareAlarmOfANewTrigger(t *testing.T) {
	testkit.CaptureJournal(t)
	f := unifitest.NewUniFiOS(t)
	n := unifitest.Notifier(t, f)
	testkit.Put(t, n.Marker, unifi.BackupFailed+"\n"+unifi.SnapshotFailed+"\n"+unifi.VolumeLow+"\n"+unifi.VolumeFull+"\n")
	if err := n.Declare(context.Background()); err != nil {
		t.Fatal(err)
	}
	created := f.Asked("POST /api/v1/alarms drive ")
	if len(created) != 1 || !strings.Contains(created[0], `"id":"unas-kit:kit.broken"`) {
		t.Errorf("got %v, want the alarm of the new trigger alone", created)
	}
	if raw, _ := os.ReadFile(n.Marker); !strings.HasSuffix(string(raw), unifi.KitBroken+"\n") {
		t.Errorf("marker %q does not list the new trigger", raw)
	}
}
