package hostgroup

import (
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// TestListHostGroups checks the document the Drive UI receives for host groups.
func TestListHostGroups(t *testing.T) {
	h := readOnly(t, testkit.FakeLIO(t))
	status, body := testkit.Call(t, h, http.MethodGet, "/api/v2/iscsi/host-groups", "", nil)
	want := `{"hostGroups":[{"id":"` + ID(testkit.Target) + `","name":"VM hosts","targetIqn":"` + testkit.Target + `",` +
		`"enabled":true,"interfaces":[{"interfaceName":"enp0s2"}],"hostInitiators":[{"iqn":"` + testkit.Host + `","os":"linux"}]}]}`
	if status != http.StatusOK || body != want {
		t.Errorf("got %d\n%s\nwant 200\n%s", status, body, want)
	}
}

// TestPortalInterfaces checks which interfaces a portal list reaches.
func TestPortalInterfaces(t *testing.T) {
	nics := map[string][]net.IP{"enp0s2": {net.ParseIP("192.168.1.106")}, "enp0s3": {net.ParseIP("10.0.0.5")}}
	cases := []struct {
		portals []string
		want    []string
	}{
		{[]string{"0.0.0.0:3260"}, []string{"enp0s2", "enp0s3"}},
		{[]string{"[::]:3260"}, []string{"enp0s2", "enp0s3"}},
		{[]string{"10.0.0.5:3260"}, []string{"enp0s3"}},
		{[]string{"172.16.0.1:3260", "not-a-portal", "host:3260"}, []string{}},
	}
	for _, c := range cases {
		if got := portalInterfaces(c.portals, nics); !reflect.DeepEqual(got, c.want) {
			t.Errorf("portalInterfaces(%v) = %v, want %v", c.portals, got, c.want)
		}
	}
}

// TestSystemNICs checks that the real interface list can be read.
func TestSystemNICs(t *testing.T) {
	if _, err := SystemNICs(); err != nil {
		t.Errorf("SystemNICs: %v", err)
	}
}

// TestHostGroupIDIsStableAndURLSafe checks the identifier derived from an IQN.
func TestHostGroupIDIsStableAndURLSafe(t *testing.T) {
	id := ID(testkit.Target)
	if id != ID(testkit.Target) || id == ID(testkit.Host) || len(id) != 16 || strings.ContainsAny(id, ":/.") {
		t.Errorf("unexpected id %q", id)
	}
}

// TestCreateHostGroup checks the change sent to LIO and the answer.
func TestCreateHostGroup(t *testing.T) {
	s := newSetup(t)
	status, answer := s.send(t, http.MethodPost, "host-groups", groupBody, nil)
	if status != http.StatusOK || !strings.Contains(answer, `"id":"`+ID(groupTarget)+`","name":"Lab","targetIqn":"`+groupTarget+`"`) {
		t.Fatalf("got %d %s", status, answer)
	}
	want := map[string]any{
		"iqn": groupTarget, "alias": "Lab", "enabled": true, "backstores": []string{"vm1"},
		"initiators": []map[string]string{{"iqn": "iqn.2026-12.lan.lab:h1", "tag": "linux"}},
	}
	if !reflect.DeepEqual(s.lio.Ops, []string{"create_target"}) || !reflect.DeepEqual(s.lio.Params, want) {
		t.Errorf("sent %v %v\nwant create_target %v", s.lio.Ops, s.lio.Params, want)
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
		{"existing target", groupTarget, testkit.Target, http.StatusConflict},
		{"no interface", `{"interfaceName":"enp0s2"}`, ``, http.StatusBadRequest},
		{"bad host IQN", "iqn.2026-12.lan.lab:h1", "h1; reboot", http.StatusBadRequest},
		{"host twice", host, host + "," + host, http.StatusBadRequest},
		{"host is the target", "iqn.2026-12.lan.lab:h1", groupTarget, http.StatusBadRequest},
		{"bad system", `"os":"linux"`, `"os":"beos"`, http.StatusBadRequest},
		{"unknown LUN", testkit.Serial, "nope", http.StatusBadRequest},
	}
	for _, c := range cases {
		s := newSetup(t)
		status, answer := s.send(t, http.MethodPost, "host-groups", strings.Replace(groupBody, c.old, c.replacement, 1), nil)
		if status != c.status || len(s.lio.Ops) != 0 {
			t.Errorf("%s: got %d %s, sent %v, want %d and nothing sent", c.name, status, answer, s.lio.Ops, c.status)
		}
	}
}

// TestUpdateHostGroup checks a rename with a new host and a new LUN, as the editor sends them.
func TestUpdateHostGroup(t *testing.T) {
	s := newSetup(t)
	s.addLUN(t, "db1")
	body := `{"name":"Lab 2","lunIds":["` + testkit.Serial + `","` + newSerial + `","` + newSerial + `"],"hostInitiators":[{"iqn":"` + testkit.Host + `","os":"linux"},{"iqn":"` + secondHost + `","os":"macos"}]}`
	status, answer := s.send(t, http.MethodPatch, "host-groups/"+ID(testkit.Target), body, nil)
	if status != http.StatusOK || !strings.Contains(answer, `"name":"Lab 2"`) || !strings.Contains(answer, `{"iqn":"`+secondHost+`","os":"macos"}`) {
		t.Fatalf("got %d %s", status, answer)
	}
	want := map[string]any{
		"iqn": testkit.Target, "alias": "Lab 2", "backstores": []string{"vm1", "db1"},
		"initiators": []map[string]string{{"iqn": testkit.Host, "tag": "linux"}, {"iqn": secondHost, "tag": "macos"}},
	}
	if !reflect.DeepEqual(s.lio.Params, want) {
		t.Errorf("sent %v\nwant %v", s.lio.Params, want)
	}
	targets, err := lio.Reader{Root: s.lio.Root}.Targets()
	if err != nil || len(targets) != 1 || !slices.Contains(targets[0].Backstores, "vm1") || !slices.Contains(targets[0].Backstores, "db1") {
		t.Errorf("both LUNs should be exported by the group: %+v, %v", targets, err)
	}
	if !strings.Contains(s.journal.String(), "level=INFO msg=applied method=PATCH ") {
		t.Errorf("the change is missing from the journal: %s", s.journal.String())
	}
}

// TestUpdateHostGroupSwitch checks that only the asked field reaches LIO.
func TestUpdateHostGroupSwitch(t *testing.T) {
	s := newSetup(t)
	status, answer := s.send(t, http.MethodPatch, "host-groups/"+ID(testkit.Target), `{"enabled":false}`, nil)
	if status != http.StatusOK || !strings.Contains(answer, `"enabled":false`) {
		t.Fatalf("got %d %s", status, answer)
	}
	if want := map[string]any{"iqn": testkit.Target, "enabled": false}; !reflect.DeepEqual(s.lio.Params, want) {
		t.Errorf("sent %v, want %v", s.lio.Params, want)
	}
}

// TestUpdateWithNothingToChange checks that an unchanged or ignored field does not reach LIO.
func TestUpdateWithNothingToChange(t *testing.T) {
	s := newSetup(t)
	body := `{"name":"VM hosts","targetIqn":"` + testkit.Target + `","interfaces":[{"interfaceName":"enp0s2"}],"enabled":true}`
	if status, answer := s.send(t, http.MethodPatch, "host-groups/"+ID(testkit.Target), body, nil); status != http.StatusOK {
		t.Errorf("got %d %s, want 200", status, answer)
	}
	if len(s.lio.Ops) != 0 {
		t.Errorf("nothing had to change, sent %v", s.lio.Ops)
	}
}

// TestUpdateHostGroupRefusals checks that a bad patch reaches LIO in no case.
func TestUpdateHostGroupRefusals(t *testing.T) {
	s := newSetup(t)
	if status, answer := s.send(t, http.MethodPost, "host-groups", groupBody, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	group := "host-groups/" + ID(testkit.Target)
	cases := []struct {
		name, path, body string
		want             int
	}{
		{"unknown group", "host-groups/nope", `{"enabled":false}`, http.StatusNotFound},
		{"wrong type", group, `{"name":5}`, http.StatusBadRequest},
		{"new IQN", group, `{"targetIqn":"iqn.2026-12.lan.unas:other"}`, http.StatusBadRequest},
		{"bad name", group, `{"name":"bad/name"}`, http.StatusBadRequest},
		{"name of another group", group, `{"name":"Lab"}`, http.StatusConflict},
		{"subset of interfaces", group, `{"interfaces":[]}`, http.StatusBadRequest},
		{"bad host IQN", group, `{"hostInitiators":[{"iqn":"not-an-iqn"}]}`, http.StatusBadRequest},
		{"unknown LUN", group, `{"lunIds":["nope"]}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		if status, answer := s.send(t, http.MethodPatch, c.path, c.body, nil); status != c.want {
			t.Errorf("%s: got %d %s, want %d", c.name, status, answer, c.want)
		}
	}
	if !reflect.DeepEqual(s.lio.Ops, []string{"create_target"}) {
		t.Errorf("a refused patch reached LIO: %v", s.lio.Ops)
	}
}

// TestUpdateRefusedWhileInUse checks that no patch cuts off a connected host, and that additions still pass.
func TestUpdateRefusedWhileInUse(t *testing.T) {
	s := newSetup(t)
	s.lio.Connect()
	group := "host-groups/" + ID(testkit.Target)
	cuts := map[string]string{
		`{"hostInitiators":[]}`: group,
		`{"lunIds":[]}`:         group,
		`{"enabled":false}`:     group,
	}
	for body, path := range cuts {
		status, answer := s.send(t, http.MethodPatch, path, body, nil)
		if status != http.StatusConflict || !strings.Contains(answer, testkit.Host) {
			t.Errorf("%s %s: got %d %s, want 409 naming the host", path, body, status, answer)
		}
	}
	if len(s.lio.Ops) != 0 {
		t.Fatalf("a connected host was cut off: %v", s.lio.Ops)
	}
	body := `{"hostInitiators":[{"iqn":"` + testkit.Host + `","os":"linux"},{"iqn":"` + secondHost + `"}]}`
	if status, answer := s.send(t, http.MethodPatch, group, body, nil); status != http.StatusOK || !strings.Contains(answer, secondHost) {
		t.Errorf("adding a host while in use: got %d %s, want 200", status, answer)
	}
}

// TestDeleteHostGroup checks removal of a target and the unknown identifier.
func TestDeleteHostGroup(t *testing.T) {
	s := newSetup(t)
	if status, _ := s.send(t, http.MethodDelete, "host-groups/unknown", "", nil); status != http.StatusNotFound {
		t.Errorf("unknown host group: got %d, want 404", status)
	}
	status, answer := s.send(t, http.MethodDelete, "host-groups/"+ID(testkit.Target), "", nil)
	if status != http.StatusOK || answer != "{}" {
		t.Errorf("got %d %s, want 200 {}", status, answer)
	}
	want := map[string]any{"iqn": testkit.Target}
	if !reflect.DeepEqual(s.lio.Ops, []string{"delete_target"}) || !reflect.DeepEqual(s.lio.Params, want) {
		t.Errorf("sent %v %v", s.lio.Ops, s.lio.Params)
	}
}

// TestDeleteHostGroupRefusedWhileInUse checks that a group with a connected host is kept.
func TestDeleteHostGroupRefusedWhileInUse(t *testing.T) {
	s := newSetup(t)
	s.lio.Connect()
	status, answer := s.send(t, http.MethodDelete, "host-groups/"+ID(testkit.Target), "", nil)
	if status != http.StatusConflict || !strings.Contains(answer, testkit.Host) || len(s.lio.Ops) != 0 {
		t.Errorf("got %d %s, sent %v, want 409 naming the host and no change", status, answer, s.lio.Ops)
	}
}
