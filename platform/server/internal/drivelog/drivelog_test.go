package drivelog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

const (
	owner   = "945b8465-931c-4b49-ac8e-f5643d1e105c"
	lunID   = "d2ac2638-147a-40bd-bccd-d73e47173442"
	labIQN  = "iqn.2026-12.lan.unas:lab"
	labName = "Lab"
)

// TestRowIsWhatDriveReads compares a row with the one Drive 4.7.13 showed
// on a UNAS Pro, byte for byte.
func TestRowIsWhatDriveReads(t *testing.T) {
	e := event{
		kind:  lunCreated,
		texts: map[string]string{"user": "Tommy Vinhas", "lun": "kit-syslog-test", "storagePool": "Storage Pool 1", "lunSize": "20 GB"},
		ids:   map[string]string{"performedBy": owner, "lun": lunID},
	}
	got := e.row(7)
	want := Row{
		Name: "LunCreatedV1", Severity: 1, AtMicro: 7,
		Data:  []byte("\x0a\x0cTommy Vinhas\x12\x0fkit-syslog-test\x1a\x0eStorage Pool 1\x22\x0520 GB"),
		Panel: []byte("\x0a\x26\x0a\x24" + owner + "\x12\x26\x0a\x24" + lunID),
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("row differs (-want +got):\n%s", diff)
	}
	e.ids["performedBy"] = ""
	if got := e.row(7).Panel; string(got) != "\x12\x26\x0a\x24"+lunID {
		t.Errorf("panel without author is %q", got)
	}
	long := strings.Repeat("x", 200)
	if got := field(1, []byte(long)); string(got) != "\x0a\xc8\x01"+long {
		t.Errorf("a text of 200 bytes is encoded %q", got[:4])
	}
}

// names returns the events as "name lun hostGroup", in order.
func names(events []event) []string {
	out := []string{}
	for _, e := range events {
		out = append(out, strings.Join(strings.Fields(e.kind.name+" "+e.texts["lun"]+" "+e.texts["hostGroup"]), " "))
	}
	return out
}

// TestChangesOf checks which events each kind of change gives.
func TestChangesOf(t *testing.T) {
	vm1 := lio.Backstore{Name: "vm1", Serial: "s1", SizeBytes: 2e9}
	db1 := lio.Backstore{Name: "db1", Serial: "s2", SizeBytes: 1e9}
	hosts := lio.Target{IQN: "iqn.a", Alias: "VM hosts", Enabled: true, Backstores: []string{"vm1"}}
	lab := lio.Target{IQN: labIQN, Enabled: true}
	base := lio.State{Stores: []lio.Backstore{vm1}, Targets: []lio.Target{hosts}}
	grown, off, both := vm1, hosts, hosts
	grown.SizeBytes, off.Enabled, both.Backstores = 21474836480, false, []string{"vm1", "db1"}
	for name, c := range map[string]struct {
		after lio.State
		want  []string
	}{
		"nothing":       {base, []string{}},
		"lun created":   {lio.State{Stores: []lio.Backstore{vm1, db1}, Targets: []lio.Target{both}}, []string{"LunCreatedV1 db1", "LunMappedToHostGroupV1 db1 VM hosts"}},
		"lun resized":   {lio.State{Stores: []lio.Backstore{grown}, Targets: []lio.Target{hosts}}, []string{"LunSizeChangedV1 vm1"}},
		"lun removed":   {lio.State{Targets: []lio.Target{{IQN: "iqn.a", Alias: "VM hosts", Enabled: true}}}, []string{"LunRemovedV1 vm1"}},
		"lun unmapped":  {lio.State{Stores: []lio.Backstore{vm1}, Targets: []lio.Target{{IQN: "iqn.a", Alias: "VM hosts", Enabled: true}}}, []string{"LunUnmappedFromHostGroupV1 vm1 VM hosts"}},
		"group created": {lio.State{Stores: []lio.Backstore{vm1}, Targets: []lio.Target{hosts, lab}}, []string{"HostGroupCreatedV1 " + labIQN}},
		"group off":     {lio.State{Stores: []lio.Backstore{vm1}, Targets: []lio.Target{off}}, []string{"HostGroupDisabledV1 VM hosts"}},
		"group deleted": {lio.State{Stores: []lio.Backstore{vm1}}, []string{"HostGroupDeletedV1 VM hosts"}},
	} {
		if diff := cmp.Diff(c.want, names(changesOf(base, c.after))); diff != "" {
			t.Errorf("%s (-want +got):\n%s", name, diff)
		}
	}
	back := names(changesOf(lio.State{Stores: []lio.Backstore{vm1}, Targets: []lio.Target{off}}, base))
	if diff := cmp.Diff([]string{"HostGroupEnabledV1 VM hosts"}, back); diff != "" {
		t.Errorf("group on (-want +got):\n%s", diff)
	}
	resized := changesOf(base, lio.State{Stores: []lio.Backstore{grown}, Targets: []lio.Target{hosts}})[0]
	if resized.texts["lunSize"] != "21.47 GB" || resized.ids["lun"] != "s1" {
		t.Errorf("resized LUN reads %v %v", resized.texts, resized.ids)
	}
}

// recorded is a recorder on a fake LIO, with what it wrote.
type recorded struct {
	*Recorder
	changer *testkit.Changer
	rows    []Row
}

// newRecorded returns a recorder whose parts answer as a healthy NAS does.
func newRecorded(t *testing.T) *recorded {
	root := testkit.FakeLIO(t)
	r := &recorded{changer: &testkit.Changer{T: t, Root: root}}
	r.Recorder = &Recorder{
		LIO:    lio.NewStore(lio.Reader{Root: root}, r.changer),
		Author: func(context.Context, string) (string, error) { return "Tommy Vinhas", nil },
		Pool:   func(context.Context) (string, error) { return "Storage Pool 1", nil },
		Known:  func(context.Context) error { return nil },
		Write:  func(_ context.Context, rows []Row) error { r.rows = append(r.rows, rows...); return nil },
		Now:    testkit.FixedNow,
	}
	return r
}

// change applies one operation of the helper between the two readings of LIO.
func (r *recorded) change(actor Actor, op string, params map[string]any) {
	applied := r.Watch(actor)
	if err := r.LIO.Apply(context.Background(), op, params); err != nil {
		r.changer.T.Fatal(err)
	}
	applied()
	r.Pending.Wait()
}

// TestRecorderWritesWhatChanged checks the rows of a change, their author and their order.
func TestRecorderWritesWhatChanged(t *testing.T) {
	r := newRecorded(t)
	target := map[string]any{"iqn": labIQN, "alias": labName, "enabled": true, "backstores": []string{}, "initiators": []map[string]string{}}
	r.change(Actor{UserID: owner}, "create_target", target)
	at := testkit.FixedNow().UnixMicro()
	want := []Row{{
		Name: "HostGroupCreatedV1", Severity: 1, AtMicro: at,
		Data:  []byte("\x0a\x0cTommy Vinhas\x12\x03Lab"),
		Panel: []byte("\x0a\x26\x0a\x24" + owner + "\x12\x12\x0a\x10" + hostgroup.ID(labIQN)),
	}}
	if diff := cmp.Diff(want, r.rows); diff != "" {
		t.Fatalf("rows differ (-want +got):\n%s", diff)
	}
	r.rows = nil
	r.change(Actor{Program: "Kubernetes CSI driver"}, "delete_target", map[string]any{"iqn": testkit.Target})
	if len(r.rows) != 1 || r.rows[0].Name != "HostGroupDeletedV1" || !strings.Contains(string(r.rows[0].Data), "Kubernetes CSI driver") {
		t.Fatalf("rows of a program: %+v", r.rows)
	}
	if strings.Contains(string(r.rows[0].Panel), owner) || len(r.rows[0].Panel) == 0 {
		t.Errorf("panel of a program: %q", r.rows[0].Panel)
	}
	r.rows = nil
	r.change(Actor{UserID: owner}, "set_chap", map[string]any{"iqn": labIQN, "enabled": false})
	if len(r.rows) != 0 {
		t.Errorf("a change that Drive has no event for wrote %+v", r.rows)
	}
	var none *Recorder
	none.Watch(Actor{})()
}

// TestRecorderGivesUp checks that nothing is written when Drive changed its
// events, when the author is unknown, and that a failure to ask is asked again.
func TestRecorderGivesUp(t *testing.T) {
	journal := testkit.CaptureJournal(t)
	target := map[string]any{"iqn": labIQN, "alias": labName, "enabled": true, "backstores": []string{}, "initiators": []map[string]string{}}
	r := newRecorded(t)
	asked := 0
	r.Known = func(context.Context) error {
		if asked++; asked == 1 {
			return errors.New("Drive is starting")
		}
		return nil
	}
	r.change(Actor{UserID: owner}, "create_target", target)
	if len(r.rows) != 0 || r.Refused() != nil {
		t.Fatalf("rows %d, refused %v after a failure to ask", len(r.rows), r.Refused())
	}
	r.change(Actor{UserID: owner}, "delete_target", map[string]any{"iqn": labIQN})
	r.change(Actor{UserID: owner}, "create_target", target)
	if len(r.rows) != 2 || asked != 2 {
		t.Fatalf("rows %d, asked %d: want Drive asked until it answers, then no more", len(r.rows), asked)
	}
	r.Author = func(context.Context, string) (string, error) { return "", errors.New("no such user") }
	r.change(Actor{UserID: owner}, "delete_target", map[string]any{"iqn": labIQN})
	if len(r.rows) != 2 {
		t.Errorf("rows written without an author")
	}

	changed := newRecorded(t)
	changed.Known = func(context.Context) error { return ErrChanged }
	changed.change(Actor{UserID: owner}, "create_target", target)
	if len(changed.rows) != 0 || !errors.Is(changed.Refused(), ErrChanged) {
		t.Errorf("rows %d, refused %v when Drive changed its events", len(changed.rows), changed.Refused())
	}
	if !strings.Contains(journal.String(), "events not written") {
		t.Errorf("journal says nothing:\n%s", journal)
	}
}

// fakePsql writes a psql that keeps its arguments and its input, prints out and exits with code.
func fakePsql(t *testing.T, out string, code int) (bin, seen string) {
	dir := t.TempDir()
	bin, seen = filepath.Join(dir, "psql"), filepath.Join(dir, "seen")
	script := "#!/bin/sh\necho \"$@\" > " + seen + "\ncat >> " + seen + "\necho '" + out + "'\n"
	if code != 0 {
		script += "echo 'NOTICE: noise' >&2\necho 'ERROR: relation gone' >&2\nexit 3\n"
	}
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, seen
}

// TestPostgres checks the statement psql receives, and what is refused before it runs.
func TestPostgres(t *testing.T) {
	ctx := context.Background()
	bin, seen := fakePsql(t, "", 0)
	rows := []Row{{Name: "LunRemovedV1", Severity: 2, Data: []byte("\x0a\x01a"), AtMicro: 42}, {Name: "HostGroupDeletedV1", Severity: 2, Panel: []byte{0xff}, AtMicro: 43}}
	if err := (Postgres{Bin: bin}).Write(ctx, rows); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	want := "-X -q -A -t -w -v ON_ERROR_STOP=1 -h 127.0.0.1 -U unifi-drive -d unifi-drive -f -\n" +
		"insert into system_events (created_at, event_type, severity, event_name, data, panel_data) values\n" +
		"(timestamptz 'epoch' + 42 * interval '1 microsecond', 17, 2, 'LunRemovedV1', decode('0a0161', 'hex'), decode('', 'hex')),\n" +
		"(timestamptz 'epoch' + 43 * interval '1 microsecond', 17, 2, 'HostGroupDeletedV1', decode('', 'hex'), decode('ff', 'hex'));\n"
	if diff := cmp.Diff(want, string(got)); diff != "" {
		t.Errorf("psql received (-want +got):\n%s", diff)
	}
	if err := (Postgres{Bin: bin}).Write(ctx, []Row{{Name: "x'; drop table users; --"}}); err == nil {
		t.Error("an event name with a quote was sent")
	}
	if err := (Postgres{Bin: bin}).Write(ctx, nil); err != nil {
		t.Errorf("no row: %v", err)
	}
	bad, _ := fakePsql(t, "", 3)
	if err := (Postgres{Bin: bad}).Write(ctx, rows); err == nil || !strings.HasSuffix(err.Error(), "ERROR: relation gone") {
		t.Errorf("got %v, want the last line of psql", err)
	}
	if _, err := (Postgres{Bin: filepath.Join(t.TempDir(), "absent")}).PoolName(ctx, testkit.Pool); err == nil {
		t.Error("a psql that does not exist gave a pool")
	}
}

// TestPoolName checks the name of the pool and the identifiers that never reach psql.
func TestPoolName(t *testing.T) {
	ctx := context.Background()
	bin, seen := fakePsql(t, "1", 0)
	name, err := Postgres{Bin: bin}.PoolName(ctx, testkit.Pool)
	if err != nil || name != "Storage Pool 1" {
		t.Fatalf("got %q, %v", name, err)
	}
	if got, _ := os.ReadFile(seen); !strings.HasSuffix(string(got), "select number from storage_pools where id = '"+testkit.Pool+"';\n") {
		t.Errorf("psql received %q", got)
	}
	if _, err := (Postgres{Bin: bin}).PoolName(ctx, "1' or '1'='1"); err == nil {
		t.Error("an identifier that is not a UUID was sent")
	}
	none, _ := fakePsql(t, "", 0)
	if _, err := (Postgres{Bin: none}).PoolName(ctx, testkit.Pool); err == nil {
		t.Error("a pool Drive does not know got a name")
	}
}

// definitions answers as Drive does for its events, with one sentence replaced when asked.
func definitions(replace, with string) string {
	parts := []string{}
	for _, k := range kinds {
		text := k.text
		if k.name == replace {
			text = with
		}
		parts = append(parts, `"`+k.name+`":{"title":"t","description":"`+text+`"}`)
	}
	return `{"types":{"iscsi":"iSCSI"},"events":{` + strings.Join(parts, ",") + `}}`
}

// TestUniFi checks the name of a user, and that a sentence Drive changed is refused.
func TestUniFi(t *testing.T) {
	ctx, said, users := context.Background(), definitions("", ""), `[{"id":"`+owner+`","full_name":"Tommy Vinhas","isOwner":true},{"id":"u2","full_name":""}]`
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/api/users" && req.Header.Get("X-Source") == "unas-kit":
			_, _ = w.Write([]byte(users))
		case req.URL.Path == definitionsPath && req.Header.Get("X-UserId") == owner && req.Header.Get("X-UserRole") == "owner":
			_, _ = w.Write([]byte(said))
		default:
			http.Error(w, "refused", http.StatusForbidden)
		}
	}))
	defer api.Close()
	u := UniFi{Core: api.URL, Drive: api.URL}
	if name, err := u.FullName(ctx, owner); err != nil || name != "Tommy Vinhas" {
		t.Errorf("got %q, %v", name, err)
	}
	for _, id := range []string{"u2", "nobody"} {
		if _, err := u.FullName(ctx, id); err == nil {
			t.Errorf("user %s got a name", id)
		}
	}
	if err := u.Known(ctx); err != nil {
		t.Errorf("events as the kit writes them: %v", err)
	}
	said = definitions("LunRemovedV1", "{admin} removed {lun}.")
	if err := u.Known(ctx); !errors.Is(err, ErrChanged) || !strings.Contains(err.Error(), "LunRemovedV1") {
		t.Errorf("a changed sentence gives %v", err)
	}
	said = `{"events":{}}`
	if err := u.Known(ctx); !errors.Is(err, ErrChanged) {
		t.Errorf("events Drive no longer has give %v", err)
	}
	users = `[{"id":"u2","full_name":"x"}]`
	if err := u.Known(ctx); err == nil || errors.Is(err, ErrChanged) {
		t.Errorf("no owner gives %v", err)
	}
	users = `not json`
	if _, err := u.FullName(ctx, owner); err == nil {
		t.Error("a broken answer gave a name")
	}
	if err := (UniFi{Core: "http://127.0.0.1:1", Drive: api.URL}).Known(ctx); err == nil || errors.Is(err, ErrChanged) {
		t.Errorf("an API that does not answer gives %v", err)
	}
}
