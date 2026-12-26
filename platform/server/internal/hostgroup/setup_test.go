package hostgroup

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	groupBody   = `{"name":"Lab","targetIqn":"iqn.2026-12.lan.unas:lab","lunIds":["` + testkit.Serial + `"],"interfaces":[{"interfaceName":"enp0s2"}],"hostInitiators":[{"iqn":"iqn.2026-12.lan.lab:h1","os":"linux"}],"enabled":true}`
	groupTarget = "iqn.2026-12.lan.unas:lab"
	secondHost  = "iqn.2026-12.lan.lab:h2"
	// newSerial is the identifier of the LUN that addLUN gives the tree.
	newSerial = "serial-db1"
)

// oneNIC is the interface list of the UNAS: one port with one address.
func oneNIC() (map[string][]net.IP, error) {
	return map[string][]net.IP{"enp0s2": {net.ParseIP("192.168.1.106")}}, nil
}

// setup is the host groups of a fake LIO tree, behind their routes, with
// changes allowed to the owner.
type setup struct {
	lio     *testkit.Changer
	journal *testkit.Journal
	h       http.Handler
}

// newSetup serves the host groups of the fake LIO tree of the tests.
func newSetup(t *testing.T) setup {
	t.Helper()
	root := testkit.FakeLIO(t)
	s := setup{lio: &testkit.Changer{T: t, Root: root}, journal: testkit.CaptureJournal(t)}
	store := lio.NewStore(lio.Reader{Root: root}, s.lio)
	mux := http.NewServeMux()
	h := Handler{Groups: &Service{LIO: store, NICs: oneNIC}, Changes: web.Changes{Roles: []string{"owner"}, Lock: store}}
	h.ReadRoutes(mux)
	h.WriteRoutes(mux)
	s.h = mux
	return s
}

// send sends a call as the owner with a valid CSRF token, unless headers say otherwise.
func (s setup) send(t *testing.T, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	return testkit.Call(t, s.h, method, web.DrivePrefix+path, body, headers)
}

// addLUN gives the fake tree one more LUN, exported by no host group, and
// forgets that change: the tests count the ones the host groups ask for.
func (s setup) addLUN(t *testing.T, name string) {
	t.Helper()
	image := filepath.Join(t.TempDir(), name+".img")
	testkit.Put(t, image, "")
	if err := s.lio.Apply(context.Background(), "create_lun", map[string]any{"name": name, "file": image, "targets": []string{}}); err != nil {
		t.Fatal(err)
	}
	s.lio.Ops, s.lio.Params = nil, nil
}

// readOnly serves the host groups of a LIO tree by a service that changes nothing.
func readOnly(t *testing.T, root string) http.Handler {
	t.Helper()
	testkit.CaptureJournal(t)
	mux := http.NewServeMux()
	Handler{Groups: &Service{LIO: lio.NewStore(lio.Reader{Root: root}, nil), NICs: oneNIC}}.ReadRoutes(mux)
	mux.HandleFunc("PATCH "+CHAPRoute, RefuseSecret)
	return mux
}
