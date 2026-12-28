package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/config"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/drivelog"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// TestChangesReachTheSystemLogs checks that a change of Drive and a change
// of the CSI driver each give the System Logs their rows, with their author.
func TestChangesReachTheSystemLogs(t *testing.T) {
	testkit.CaptureJournal(t)
	c := csiSettings(t)
	c.WriteRoles = "owner"
	root := testkit.FakeLIO(t)
	changer := &testkit.Changer{T: t, Root: root}
	svc := newService(context.Background(), c, platform{
		lio: lio.NewStore(lio.Reader{Root: root}, changer), volume: testkit.NewVolume(), notify: silent{},
		now: testkit.FixedNow, nics: oneNIC, extents: storage.FileExtents,
	})
	var mu sync.Mutex
	var rows []string
	svc.journal = &drivelog.Recorder{
		LIO:    svc.lio,
		Author: func(_ context.Context, id string) (string, error) { return "user " + id, nil },
		Pool:   func(context.Context) (string, error) { return "Storage Pool 1", nil },
		Known:  func(context.Context) error { return nil },
		Now:    time.Now,
		Write: func(_ context.Context, written []drivelog.Row) error {
			mu.Lock()
			defer mu.Unlock()
			for _, r := range written {
				rows = append(rows, r.Name+" "+string(r.Data))
			}
			return nil
		},
	}
	s := writeSetup{srv: httptest.NewServer(svc.handler())}
	defer s.srv.Close()
	if status, body := s.send(t, http.MethodPost, "host-groups", groupBody, nil); status != http.StatusOK {
		t.Fatalf("host group: %d %s", status, body)
	}
	servers, err := newServers(c, svc)
	if err != nil || len(servers) != 2 {
		t.Fatalf("servers: %d, %v", len(servers), err)
	}
	req := httptest.NewRequest(http.MethodPut, csiPrefix+"volumes/"+csiVolume, strings.NewReader(`{"sizeBytes":1048576}`))
	req.Header.Set("Authorization", "Bearer "+csiToken)
	answer := httptest.NewRecorder()
	servers[1].Handler.ServeHTTP(answer, req)
	if answer.Code != http.StatusOK {
		t.Fatalf("volume: %d %s", answer.Code, answer.Body)
	}
	svc.journal.Pending.Wait()
	all := strings.Join(rows, "\n")
	for _, want := range []string{"HostGroupCreatedV1", "user " + testkit.User, "LunCreatedV1", csiDriver, csiVolume} {
		if !strings.Contains(all, want) {
			t.Errorf("the System Logs miss %q:\n%q", want, all)
		}
	}
	if j := journalOf(config.Config{PoolID: testkit.Pool, Psql: "psql"}, svc.lio); j.LIO != svc.lio || j.Write == nil || j.Pool == nil {
		t.Error("the journal of the NAS is incomplete")
	}
}
