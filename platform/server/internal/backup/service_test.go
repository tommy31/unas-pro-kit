package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	lunBody         = `{"name":"db1","storagePoolId":"` + testkit.Pool + `","quota":1,"provisionType":"thin","dataSync":"disabled","recordSize":"64K","compressionLevel":"default","hostGroupIds":[]}`
	testVolumeBytes = int64(100) << 30
	backupTasksPath = "ext/backup-tasks"
	testShare       = "Sauvegarde"
	backupBody      = `{"name":"Nightly db1","lunId":"serial-db1","share":"` + testShare + `","folder":"luns/nightly","enabled":false,"frequency":"daily","weekday":0,"hour":12,"minute":30,"keep":2}`
)

// fakeVolume stands for the volume of the LUN images: it copies files whole
// and reads the real space, unless a test replaces one of its calls.
type fakeVolume struct {
	clone, overwrite func(src, dst string) error
	free, capacity   func(dir string) (int64, error)
}

func (v *fakeVolume) Check(string) error                   { return nil }
func (v *fakeVolume) Clone(src, dst string) error          { return v.clone(src, dst) }
func (v *fakeVolume) CloneOver(src, dst string) error      { return v.overwrite(src, dst) }
func (v *fakeVolume) FreeBytes(dir string) (int64, error)  { return v.free(dir) }
func (v *fakeVolume) TotalBytes(dir string) (int64, error) { return v.capacity(dir) }

// silent drops the events a service raises.
type silent struct{}

func (silent) Raise(string, string) {}

// setup is the backup tasks over a fake LIO tree, with one shared drive and
// one LUN, db1, that holds "before". Changes are allowed to the owner.
type setup struct {
	lio       *testkit.Changer
	journal   *testkit.Journal
	lunDir    string
	shares    string
	volume    *fakeVolume
	space     *space.Service
	snapshots *snapshot.Service
	b         *Service
	h         http.Handler
}

// newSetup starts that service. The copies in progress end with the test.
func newSetup(t *testing.T) setup {
	t.Helper()
	root := testkit.FakeLIO(t)
	s := setup{lio: &testkit.Changer{T: t, Root: root}, journal: testkit.CaptureJournal(t), lunDir: t.TempDir(), shares: t.TempDir()}
	s.volume = &fakeVolume{clone: testkit.CopyStart, overwrite: testkit.CopyOver, free: storage.FreeBytes, capacity: storage.TotalBytes}
	store := lio.NewStore(lio.Reader{Root: root}, s.lio)
	s.space = &space.Service{Volume: s.volume, Notify: silent{}, LunDir: s.lunDir, SharesDir: s.shares}
	luns := &lun.Service{LIO: store, PoolID: testkit.Pool, Dir: s.lunDir, Volume: s.volume}
	for _, dir := range []string{filepath.Join(testShare, shareDataDir), ".temp", "homes"} {
		if err := os.MkdirAll(filepath.Join(s.shares, dir), 0o770); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Service{
		LIO: store, Dir: s.lunDir, SharesDir: s.shares, Volume: s.volume, Space: s.space, LUNs: luns,
		Notify: silent{}, Now: testkit.FixedNow, Work: ctx, Copy: SparseCopy,
	}
	s.b = b
	s.snapshots = &snapshot.Service{
		LIO: store, Dir: s.lunDir, Volume: s.volume, Space: s.space, LUNs: luns, Notify: silent{},
		Now: func() time.Time { return b.Now() }, Extents: storage.FileExtents,
	}
	luns.Snapshots, b.Snapshots = s.snapshots, s.snapshots
	t.Cleanup(func() {
		cancel()
		b.jobs.Wait()
	})
	gate := web.Changes{Roles: []string{"owner"}, Lock: store}
	mux := http.NewServeMux()
	lun.Handler{LUNs: luns, Changes: gate}.ReadRoutes(mux)
	lun.Handler{LUNs: luns, Changes: gate}.WriteRoutes(mux)
	snapshot.Handler{Snapshots: s.snapshots, Changes: gate}.ReadRoutes(mux)
	snapshot.Handler{Snapshots: s.snapshots, Changes: gate}.WriteRoutes(mux)
	Handler{Backups: b, Changes: gate}.Routes(mux)
	s.h = testkit.OverHTTP(t, mux)
	if status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	testkit.WriteStart(t, filepath.Join(s.lunDir, "db1.img"), "before")
	return s
}

// send sends a call as the owner with a valid CSRF token, unless headers say otherwise.
func (s setup) send(t *testing.T, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	return testkit.Call(t, s.h, method, web.DrivePrefix+path, body, headers)
}

// images lists the files left in the LUN directory.
func (s setup) images(t *testing.T) []string {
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

// reserve gives the service the default reserve, on volumes that have the
// given share of their space free.
func (s setup) reserve(freePercent int64) {
	s.space.Reserve = space.Reserve{WarnPercent: 15, BlockPercent: 10}
	s.volume.capacity = func(string) (int64, error) { return testVolumeBytes, nil }
	s.volume.free = func(string) (int64, error) { return testVolumeBytes / 100 * freePercent, nil }
}

// task creates a task from a body and returns its identifier.
func (s setup) task(t *testing.T, body string) string {
	t.Helper()
	status, answer := s.send(t, http.MethodPost, backupTasksPath, body, nil)
	if status != http.StatusOK {
		t.Fatalf("create task: %d %s", status, answer)
	}
	var doc backupTaskJSON
	if err := json.Unmarshal([]byte(answer), &doc); err != nil || !backupIDPattern.MatchString(doc.ID) {
		t.Fatalf("task answer %s: %v", answer, err)
	}
	return doc.ID
}

// run starts a task and waits for the end of its copy.
func (s setup) run(t *testing.T, id string) {
	t.Helper()
	if status, answer := s.send(t, http.MethodPost, backupTasksPath+"/"+id+"/run", "", nil); status != http.StatusOK {
		t.Fatalf("run: %d %s", status, answer)
	}
	s.b.jobs.Wait()
}

// tasks returns the tasks as the page lists them.
func (s setup) tasks(t *testing.T) []backupTaskJSON {
	t.Helper()
	status, answer := s.send(t, http.MethodGet, backupTasksPath, "", nil)
	var doc struct{ Tasks []backupTaskJSON }
	if err := json.Unmarshal([]byte(answer), &doc); status != http.StatusOK || err != nil {
		t.Fatalf("list tasks: %d %s %v", status, answer, err)
	}
	return doc.Tasks
}

// byID returns one task of the list of the page.
func (s setup) byID(t *testing.T, id string) backupTaskJSON {
	t.Helper()
	for _, task := range s.tasks(t) {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("no task %s in the list", id)
	return backupTaskJSON{}
}

// copies returns the names of the files in the folder that receives db1.
func (s setup) copies(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.shares, testShare, shareDataDir, "luns", "nightly", "db1"))
	if errors.Is(err, os.ErrNotExist) {
		return []string{}
	}
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// frozen returns the files left in the snapshot directory of db1.
func (s setup) frozen(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.lunDir, snapshot.Dir, "db1"))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestBackupTaskCopiesTheLUN checks that a run leaves a whole image and its
// description in the shared drive, and nothing else anywhere.
func TestBackupTaskCopiesTheLUN(t *testing.T) {
	s := newSetup(t)
	id := s.task(t, backupBody)
	s.run(t, id)
	const stamp = "20261224T120000Z"
	if got := s.copies(t); !reflect.DeepEqual(got, []string{stamp + ".img", stamp + ".json"}) {
		t.Fatalf("shared drive holds %v, want one image and its description", got)
	}
	dir := filepath.Join(s.shares, testShare, shareDataDir, "luns", "nightly", "db1")
	if got := testkit.ReadStart(t, filepath.Join(dir, stamp+".img"), 6); got != "before" {
		t.Errorf("copy holds %q, want the data of the LUN", got)
	}
	info, err := os.Stat(filepath.Join(dir, stamp+".img"))
	if err != nil || info.Size() != 1000000000 || info.Mode().Perm() != backupFileMode {
		t.Errorf("copy: %v, size and mode %v, want the size of the LUN and mode 660", err, info)
	}
	raw, err := os.ReadFile(filepath.Join(dir, stamp+".json"))
	var sidecar backupSidecar
	if json.Unmarshal(raw, &sidecar) != nil || err != nil {
		t.Fatalf("description: %v %s", err, raw)
	}
	want := backupSidecar{LunName: "db1", LunID: "serial-db1", SizeBytes: 1000000000, WriteCache: true, TakenAt: testkit.FixedNow(), Task: "Nightly db1"}
	if sidecar != want {
		t.Errorf("description %+v, want %+v", sidecar, want)
	}
	if got := s.frozen(t); len(got) != 0 {
		t.Errorf("snapshot directory holds %v after the run, want nothing", got)
	}
	tasks := s.tasks(t)
	if len(tasks) != 1 || tasks[0].Last == nil || tasks[0].Last.State != backupSuccessful || tasks[0].Last.Copy != stamp+".img" || tasks[0].LunName != "db1" || tasks[0].Running != nil || tasks[0].Next != nil {
		t.Errorf("tasks after the run: %+v", tasks)
	}
	if !strings.Contains(s.journal.String(), `level=INFO msg="backup task done" task="Nightly db1"`) {
		t.Errorf("run missing from the journal: %s", s.journal.String())
	}
}

// TestBackupKeepsTheLastCopies checks that the oldest copies are deleted
// beyond those to keep, and that a file that is not a copy stays.
func TestBackupKeepsTheLastCopies(t *testing.T) {
	s := newSetup(t)
	id := s.task(t, strings.Replace(backupBody, `"keep":2`, `"keep":1`, 1))
	s.run(t, id)
	testkit.Put(t, filepath.Join(s.shares, testShare, shareDataDir, "luns", "nightly", "db1", "notes.txt"), "mine")
	s.b.Now = func() time.Time { return testkit.FixedNow().Add(time.Minute) }
	s.run(t, id)
	if got := s.copies(t); !reflect.DeepEqual(got, []string{"20261224T120100Z.img", "20261224T120100Z.json", "notes.txt"}) {
		t.Errorf("shared drive holds %v, want the last copy and the file that is not one", got)
	}
}

// TestBackupTaskRefusals checks every refused call, and that it starts nothing.
func TestBackupTaskRefusals(t *testing.T) {
	with := func(old, new string) string { return strings.Replace(backupBody, old, new, 1) }
	s := newSetup(t)
	id := s.task(t, backupBody)
	one := backupTasksPath + "/" + id
	cases := []struct {
		name, method, path, body string
		headers                  map[string]string
		status                   int
	}{
		{"no body", http.MethodPost, backupTasksPath, "", nil, http.StatusBadRequest},
		{"bad name", http.MethodPost, backupTasksPath, with("Nightly db1", "../x"), nil, http.StatusBadRequest},
		{"folder that climbs", http.MethodPost, backupTasksPath, with("luns/nightly", "luns/../.."), nil, http.StatusBadRequest},
		{"hidden folder", http.MethodPost, backupTasksPath, with("luns/nightly", ".trashcan"), nil, http.StatusBadRequest},
		{"folder that ends with a slash", http.MethodPost, backupTasksPath, with("luns/nightly", "luns/"), nil, http.StatusBadRequest},
		{"folder too deep", http.MethodPost, backupTasksPath, with("luns/nightly", "a/b/c/d/e"), nil, http.StatusBadRequest},
		{"unknown share", http.MethodPost, backupTasksPath, with(testShare, "homes"), nil, http.StatusBadRequest},
		{"hidden share", http.MethodPost, backupTasksPath, with(testShare, ".temp"), nil, http.StatusBadRequest},
		{"unknown LUN", http.MethodPost, backupTasksPath, with("serial-db1", "nope"), nil, http.StatusNotFound},
		{"nothing to keep", http.MethodPost, backupTasksPath, with(`"keep":2`, `"keep":0`), nil, http.StatusBadRequest},
		{"bad frequency", http.MethodPost, backupTasksPath, with("daily", "yearly"), nil, http.StatusBadRequest},
		{"by a viewer", http.MethodPost, backupTasksPath, backupBody, map[string]string{"X-UserRole": "viewer"}, http.StatusForbidden},
		{"update with a bad name", http.MethodPatch, one, with("Nightly db1", ""), nil, http.StatusBadRequest},
		{"update an unknown task", http.MethodPatch, backupTasksPath + "/0123456789abcdef", backupBody, nil, http.StatusNotFound},
		{"run an unknown task", http.MethodPost, backupTasksPath + "/0123456789abcdef/run", "", nil, http.StatusNotFound},
		{"run a bad identifier", http.MethodPost, backupTasksPath + "/..%2Fx/run", "", nil, http.StatusNotFound},
		{"cancel a task at rest", http.MethodPost, one + "/cancel", "", nil, http.StatusConflict},
		{"delete an unknown task", http.MethodDelete, backupTasksPath + "/0123456789abcdef", "", nil, http.StatusNotFound},
	}
	for _, c := range cases {
		if status, answer := s.send(t, c.method, c.path, c.body, c.headers); status != c.status {
			t.Errorf("%s: got %d %s, want %d", c.name, status, answer, c.status)
		}
	}
	s.b.jobs.Wait()
	if tasks := s.tasks(t); len(tasks) != 1 || tasks[0].Last != nil || len(s.copies(t)) != 0 {
		t.Errorf("a refused call changed something: %+v %v", tasks, s.copies(t))
	}
}

// TestBackupNeedsRoom checks that no copy starts when the shared drive, or
// the volume of the LUN, could not hold it.
func TestBackupNeedsRoom(t *testing.T) {
	s := newSetup(t)
	id := s.task(t, backupBody)
	s.volume.free = func(string) (int64, error) { return 1, nil }
	status, answer := s.send(t, http.MethodPost, backupTasksPath+"/"+id+"/run", "", nil)
	if status != http.StatusConflict || !strings.Contains(answer, "free space") {
		t.Errorf("run on a full shared drive: got %d %s, want 409", status, answer)
	}
	if len(s.copies(t)) != 0 || s.b.job != nil {
		t.Errorf("a refused run left %v", s.copies(t))
	}
}

// held stands in for a copy that lasts: it creates its file, says it has
// started, then waits to be cancelled.
func held(started chan<- struct{}) func(context.Context, string, string, *atomic.Int64) error {
	return func(ctx context.Context, _, dst string, copied *atomic.Int64) error {
		if err := os.WriteFile(dst, []byte("half"), 0o600); err != nil {
			return err
		}
		copied.Add(4)
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
}

// TestBackupInProgress checks what a copy in progress shows and refuses, and
// that a cancelled copy leaves no file.
func TestBackupInProgress(t *testing.T) {
	s := newSetup(t)
	id, other := s.task(t, backupBody), s.task(t, strings.Replace(backupBody, "Nightly db1", "Other", 1))
	started := make(chan struct{})
	s.b.Copy = held(started)
	one := backupTasksPath + "/" + id
	if status, answer := s.send(t, http.MethodPost, one+"/run", "", nil); status != http.StatusOK {
		t.Fatalf("run: %d %s", status, answer)
	}
	<-started
	if running := s.byID(t, id).Running; running == nil || running.CopiedBytes != 4 || running.TotalBytes <= 0 || s.byID(t, other).Running != nil {
		t.Errorf("tasks during the copy: %+v", s.tasks(t))
	}
	for name, call := range map[string][2]string{
		"run it again": {http.MethodPost, one + "/run"}, "run another": {http.MethodPost, backupTasksPath + "/" + other + "/run"},
		"delete it": {http.MethodDelete, one}, "update it": {http.MethodPatch, one},
	} {
		if status, answer := s.send(t, call[0], call[1], backupBody, nil); status != http.StatusConflict {
			t.Errorf("%s during the copy: got %d %s, want 409", name, status, answer)
		}
	}
	if status, answer := s.send(t, http.MethodPost, one+"/cancel", "", nil); status != http.StatusOK {
		t.Fatalf("cancel: %d %s", status, answer)
	}
	s.b.jobs.Wait()
	if task := s.byID(t, id); task.Last == nil || task.Last.State != backupCancelled || task.Running != nil {
		t.Errorf("task after the cancel: %+v", task)
	}
	if len(s.copies(t)) != 0 || len(s.frozen(t)) != 0 {
		t.Errorf("a cancelled copy left %v and %v", s.copies(t), s.frozen(t))
	}
}

// TestBackupThatFails checks that a copy that fails says why and leaves no file.
func TestBackupThatFails(t *testing.T) {
	s := newSetup(t)
	id := s.task(t, backupBody)
	s.b.Copy = func(_ context.Context, _, dst string, _ *atomic.Int64) error {
		testkit.Put(t, dst, "half")
		return errors.New("disk gone")
	}
	s.run(t, id)
	last := s.tasks(t)[0].Last
	if last == nil || last.State != backupFailed || !strings.Contains(last.Error, "disk gone") || last.Copy != "" {
		t.Errorf("last run: %+v, want a failure that says why", last)
	}
	if len(s.copies(t)) != 0 || len(s.frozen(t)) != 0 {
		t.Errorf("a failed copy left %v and %v", s.copies(t), s.frozen(t))
	}
	if !strings.Contains(s.journal.String(), `level=ERROR msg="backup task failed" task="Nightly db1"`) {
		t.Errorf("failure missing from the journal: %s", s.journal.String())
	}
}

// TestBackupSchedule checks that a task runs once per instant of its
// schedule, and that a run by hand does not make it run that instant again.
func TestBackupSchedule(t *testing.T) {
	s := newSetup(t)
	id := s.task(t, strings.Replace(backupBody, `"enabled":false`, `"enabled":true`, 1))
	at := func(day, hour, minute int) {
		s.b.Now = func() time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC) }
	}
	due := func(want int, when string) {
		t.Helper()
		if err := s.b.StartDue(); err != nil {
			t.Fatal(err)
		}
		s.b.jobs.Wait()
		if got := len(s.copies(t)) / 2; got != want {
			t.Errorf("%s: %d copies, want %d", when, got, want)
		}
	}
	if next := s.tasks(t)[0].Next; next == nil || !next.Equal(time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC)) {
		t.Errorf("next run %v, want 12:30", next)
	}
	at(24, 12, 29)
	due(0, "before the instant")
	at(24, 12, 31)
	due(1, "after the instant")
	due(1, "the same instant again")
	at(24, 12, 40)
	s.run(t, id)
	at(24, 12, 41)
	due(2, "after a run by hand")
	at(25, 12, 31)
	s.volume.free = func(string) (int64, error) { return 1, nil }
	due(2, "the next day on a full shared drive")
	if last := s.tasks(t)[0].Last; last == nil || last.State != backupFailed || !strings.Contains(last.Error, "free space") {
		t.Errorf("last run %+v, want the refusal kept", last)
	}
	s.volume.free = storage.FreeBytes
	due(2, "the failed instant again")
	at(26, 12, 31)
	due(2, "the day after: the two last copies are kept")
	if got := s.copies(t); got[len(got)-2] != "20261226T123100Z.img" {
		t.Errorf("copies %v, want the one of the day after", got)
	}
}

// TestBackupTaskChanges checks the update and the deletion of a task, and
// the shared drives proposed.
func TestBackupTaskChanges(t *testing.T) {
	s := newSetup(t)
	id := s.task(t, backupBody)
	s.run(t, id)
	status, answer := s.send(t, http.MethodPatch, backupTasksPath+"/"+id, strings.Replace(backupBody, "Nightly db1", "Renamed", 1), nil)
	if status != http.StatusOK || !strings.Contains(answer, `"name":"Renamed"`) || !strings.Contains(answer, `"state":"successful"`) {
		t.Errorf("update: got %d %s, want the new name and the last run", status, answer)
	}
	if status, answer := s.send(t, http.MethodGet, "ext/backup-destinations", "", nil); status != http.StatusOK || answer != `{"shares":["`+testShare+`"]}` {
		t.Errorf("destinations: got %d %s", status, answer)
	}
	if status, answer := s.send(t, http.MethodDelete, backupTasksPath+"/"+id, "", nil); status != http.StatusOK {
		t.Errorf("delete: got %d %s", status, answer)
	}
	if len(s.tasks(t)) != 0 || len(s.copies(t)) != 2 {
		t.Errorf("after the deletion: tasks %v, copies %v, want no task and the copy kept", s.tasks(t), s.copies(t))
	}
}

// TestBackupToTheDriveItself checks that a task without a folder copies the
// LUN to the shared drive itself, under the name of the LUN, and that its
// copies are listed there.
func TestBackupToTheDriveItself(t *testing.T) {
	s := newSetup(t)
	s.run(t, s.task(t, strings.Replace(backupBody, "luns/nightly", "", 1)))
	entries, err := os.ReadDir(filepath.Join(s.shares, testShare, shareDataDir, "db1"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("copies in the drive itself: %v %v, want the image and what describes it", entries, err)
	}
	status, answer := s.send(t, http.MethodGet, "ext/backup-copies?share="+testShare+"&folder=", "", nil)
	if status != http.StatusOK || !strings.Contains(answer, `"lun":"db1"`) {
		t.Errorf("copies listed in the drive itself: got %d %s", status, answer)
	}
}

// TestBackupFolders checks the folders proposed as a destination: the plain
// folders a task can name, in the drive or in one of its folders.
func TestBackupFolders(t *testing.T) {
	s := newSetup(t)
	data := filepath.Join(s.shares, testShare, shareDataDir)
	for _, dir := range []string{"luns/nightly", "luns/with space", "photos", ".hidden", "a/b/c/d"} {
		if err := os.MkdirAll(filepath.Join(data, dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	testkit.Put(t, filepath.Join(data, "luns", "file.txt"), "x")
	if err := os.Symlink(t.TempDir(), filepath.Join(data, "link")); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		"share=" + testShare:                     `{"folders":["a","luns","photos"]}`,
		"share=" + testShare + "&folder=luns":    `{"folders":["nightly"]}`,
		"share=" + testShare + "&folder=absent":  `{"folders":[]}`,
		"share=" + testShare + "&folder=link":    `{"folders":[]}`,
		"share=" + testShare + "&folder=a/b/c":   `{"folders":["d"]}`,
		"share=" + testShare + "&folder=a/b/c/d": `{"folders":[]}`,
	} {
		if status, answer := s.send(t, http.MethodGet, "ext/backup-folders?"+query, "", nil); status != http.StatusOK || answer != want {
			t.Errorf("folders of %s: got %d %s, want %s", query, status, answer, want)
		}
	}
	for _, query := range []string{"share=nowhere", "share=" + testShare + "&folder=../etc", "share=" + testShare + "&folder=a/b/c/d/e", "share=" + testShare + "&folder=a//b", "share=" + testShare + "&folder=/a"} {
		if status, _ := s.send(t, http.MethodGet, "ext/backup-folders?"+query, "", nil); status != http.StatusBadRequest {
			t.Errorf("folders of %s: got %d, want 400", query, status)
		}
	}
	if err := os.Chmod(filepath.Join(data, "photos"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(data, "photos"), 0o750) })
	if status, _ := s.send(t, http.MethodGet, "ext/backup-folders?share="+testShare+"&folder=photos", "", nil); status != http.StatusInternalServerError && os.Getuid() != 0 {
		t.Errorf("folders of an unreadable folder: got %d, want 500", status)
	}
}

// TestBackupStateFailures checks the answers when the tasks or the shared
// drives cannot be read.
func TestBackupStateFailures(t *testing.T) {
	s := newSetup(t)
	id := s.task(t, backupBody)
	testkit.Put(t, s.b.tasksPath(), "{not json")
	for _, call := range [][2]string{{http.MethodGet, backupTasksPath}, {http.MethodPost, backupTasksPath}, {http.MethodPost, backupTasksPath + "/" + id + "/run"}} {
		if status, _ := s.send(t, call[0], call[1], backupBody, nil); status != http.StatusInternalServerError {
			t.Errorf("%s %s with a broken tasks file: got %d, want 500", call[0], call[1], status)
		}
	}
	if err := s.b.StartDue(); err == nil {
		t.Error("scheduled backups with a broken tasks file: no error")
	}
	s.b.SharesDir = filepath.Join(s.shares, "gone")
	if status, _ := s.send(t, http.MethodGet, "ext/backup-destinations", "", nil); status != http.StatusInternalServerError {
		t.Errorf("destinations without the directory: got %d, want 500", status)
	}
}

// TestSparseCopy checks that a copy holds the data and the size of its
// source, keeps its holes, never replaces a file and stops when cancelled.
func TestSparseCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.img"), filepath.Join(dir, "dst.img")
	const size = 64 << 20
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int64{0, 20 << 20} {
		if _, err := f.WriteAt(bytes.Repeat([]byte("x"), 5<<20), offset); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(f.Truncate(size), f.Close()); err != nil {
		t.Fatal(err)
	}
	var copied atomic.Int64
	if err := SparseCopy(context.Background(), src, dst, &copied); err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(src)
	got, _ := os.ReadFile(dst)
	if !bytes.Equal(want, got) || len(got) != size {
		t.Errorf("copy differs from its source: %d bytes for %d", len(got), len(want))
	}
	info, _ := os.Stat(dst)
	if used := info.Sys().(*syscall.Stat_t).Blocks * 512; used > 20<<20 || copied.Load() > 20<<20 || copied.Load() < 10<<20 {
		t.Errorf("copy uses %d bytes and wrote %d, want the 10 MiB of data only", used, copied.Load())
	}
	if err := SparseCopy(context.Background(), src, dst, &copied); !errors.Is(err, os.ErrExist) {
		t.Errorf("existing destination: got %v, want exist", err)
	}
	if err := SparseCopy(context.Background(), filepath.Join(dir, "missing"), dst+"2", &copied); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing source: got %v, want not exist", err)
	}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if err := SparseCopy(stopped, src, dst+"3", &copied); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled copy: got %v, want cancelled", err)
	}
}

// TestMakeSharedDirs checks that a folder is made level by level with the
// mode of the shared drive, and that a link in the way is refused.
func TestMakeSharedDirs(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "luns", "db1")
	if _, err := makeSharedDirs(data, dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != backupDirMode {
		t.Errorf("folder: %v %v, want mode 770", err, info)
	}
	if _, err := makeSharedDirs(data, dir); err != nil {
		t.Errorf("existing folder: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(data, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := makeSharedDirs(data, filepath.Join(data, "link", "db1")); err == nil {
		t.Error("a link in the way was followed")
	}
	if _, err := makeSharedDirs(data, filepath.Dir(data)); err == nil {
		t.Error("a folder outside the shared drive was accepted")
	}
	if _, err := makeSharedDirs(filepath.Join(data, "gone"), dir); err == nil {
		t.Error("a missing shared drive was accepted")
	}
}

const backupCopiesPath = "ext/backup-copies"

// restoreBodyOf returns the body that restores the copy of db1 as db2.
func restoreBodyOf(copy string) string {
	return `{"share":"` + testShare + `","folder":"luns/nightly","lun":"db1","copy":"` + copy + `","name":"db2","hostGroupIds":[]}`
}

// copied is a service whose shared drive holds one copy of db1.
func copied(t *testing.T) (setup, string) {
	t.Helper()
	s := newSetup(t)
	s.run(t, s.task(t, backupBody))
	return s, "20261224T120000Z.img"
}

// restoreOf returns the restore the list of the page tells.
func (s setup) restoreOf(t *testing.T) *restoreJSON {
	t.Helper()
	status, answer := s.send(t, http.MethodGet, backupTasksPath, "", nil)
	var doc backupListJSON
	if err := json.Unmarshal([]byte(answer), &doc); status != http.StatusOK || err != nil {
		t.Fatalf("list: %d %s %v", status, answer, err)
	}
	return doc.Restore
}

// TestRestoreCopyAsANewLUN checks that a copy comes back as a LUN with the
// data, the size and the cache setting of the LUN it was made of.
func TestRestoreCopyAsANewLUN(t *testing.T) {
	s, copy := copied(t)
	testkit.WriteStart(t, filepath.Join(s.lunDir, "db1.img"), "after!")
	status, answer := s.send(t, http.MethodGet, backupCopiesPath+"?share="+testShare+"&folder=luns/nightly", "", nil)
	if status != http.StatusOK || !strings.Contains(answer, `{"copies":[{"lun":"db1","copy":"`+copy+`","takenAt":"2026-12-24T12:00:00Z","sizeBytes":1000000000,`) {
		t.Errorf("copies: got %d %s", status, answer)
	}
	if s.restoreOf(t) != nil {
		t.Error("a restore is told before any was asked")
	}
	if status, answer := s.send(t, http.MethodPost, backupCopiesPath+"/restore", restoreBodyOf(copy), nil); status != http.StatusOK || !strings.Contains(answer, `"state":"running"`) {
		t.Fatalf("restore: got %d %s", status, answer)
	}
	s.b.jobs.Wait()
	if got := s.restoreOf(t); got == nil || got.State != backupSuccessful || got.Name != "db2" || got.Copy != "db1/"+copy || got.At == nil {
		t.Errorf("restore after its end: %+v", got)
	}
	image := filepath.Join(s.lunDir, "db2.img")
	if got := testkit.ReadStart(t, image, 6); got != "before" {
		t.Errorf("restored LUN holds %q, want the data of the copy", got)
	}
	if info, err := os.Stat(image); err != nil || info.Mode().Perm() != lunImageMode || info.Size() != 1000000000 {
		t.Errorf("restored image: %v %v, want mode 600 and the size of the LUN", err, info)
	}
	if s.lio.Params["name"] != "db2" || s.lio.Params["write_back"] != true || s.lio.Params["size"] != int64(1000000000) {
		t.Errorf("LUN created with %v", s.lio.Params)
	}
	if status, answer := s.send(t, http.MethodGet, "luns", "", nil); !strings.Contains(answer, `"name":"db2"`) {
		t.Errorf("LUNs after the restore: got %d %s", status, answer)
	}
}

// TestRestoreCopyWithoutDescription checks that an image alone is restored,
// with the write cache off.
func TestRestoreCopyWithoutDescription(t *testing.T) {
	s, copy := copied(t)
	dir := filepath.Join(s.shares, testShare, shareDataDir, "luns", "nightly", "db1")
	if err := os.Remove(filepath.Join(dir, strings.TrimSuffix(copy, ".img")+".json")); err != nil {
		t.Fatal(err)
	}
	if status, answer := s.send(t, http.MethodPost, backupCopiesPath+"/restore", restoreBodyOf(copy), nil); status != http.StatusOK {
		t.Fatalf("restore: got %d %s", status, answer)
	}
	s.b.jobs.Wait()
	if got := s.restoreOf(t); got.State != backupSuccessful || s.lio.Params["write_back"] != false {
		t.Errorf("restore %+v with %v, want a LUN without write cache", got, s.lio.Params)
	}
}

// TestDeleteCopy checks that a copy is deleted with what describes it, and
// the refusals: a copy that is not there or is a link, and a deletion while
// a backup or a restore runs.
func TestDeleteCopy(t *testing.T) {
	s, copy := copied(t)
	dir := filepath.Join(s.shares, testShare, shareDataDir, "luns", "nightly", "db1")
	if err := os.Symlink(filepath.Join(s.lunDir, "db1.img"), filepath.Join(dir, "20200101T000000Z.img")); err != nil {
		t.Fatal(err)
	}
	with := func(old, new string) string { return strings.Replace(restoreBodyOf(copy), old, new, 1) }
	s.b.LIO.Lock()
	s.b.job = &backupJob{}
	s.b.LIO.Unlock()
	if status, answer := s.send(t, http.MethodPost, backupCopiesPath+"/delete", restoreBodyOf(copy), nil); status != http.StatusConflict {
		t.Errorf("deletion while a job runs: got %d %s, want 409", status, answer)
	}
	s.b.LIO.Lock()
	s.b.job = nil
	s.b.LIO.Unlock()
	for name, c := range map[string]struct {
		body   string
		status int
	}{
		"no body":              {"", http.StatusBadRequest},
		"unknown share":        {with(testShare, "homes"), http.StatusBadRequest},
		"copy that is no copy": {with(copy, "notes.txt"), http.StatusBadRequest},
		"LUN that climbs":      {with(`"lun":"db1"`, `"lun":".."`), http.StatusBadRequest},
		"unknown copy":         {with(copy, "20190101T000000Z.img"), http.StatusNotFound},
		"copy that is a link":  {with(copy, "20200101T000000Z.img"), http.StatusConflict},
	} {
		if status, answer := s.send(t, http.MethodPost, backupCopiesPath+"/delete", c.body, nil); status != c.status {
			t.Errorf("%s: got %d %s, want %d", name, status, answer, c.status)
		}
	}
	if got := s.copies(t); len(got) != 3 {
		t.Fatalf("after the refusals: %v, want the copy, its description and the link", got)
	}
	if status, answer := s.send(t, http.MethodPost, backupCopiesPath+"/delete", restoreBodyOf(copy), nil); status != http.StatusOK || answer != `{"deleted":"`+copy+`"}` {
		t.Errorf("deletion: got %d %s", status, answer)
	}
	if got := s.copies(t); len(got) != 1 || got[0] != "20200101T000000Z.img" {
		t.Errorf("after the deletion: %v, want the link alone", got)
	}
	if _, err := os.Stat(filepath.Join(s.lunDir, "db1.img")); err != nil {
		t.Errorf("the image the link names: %v, want it untouched", err)
	}
}

// TestRestoreCopyRefusals checks every refused restore, and that it leaves
// no image and no LUN.
func TestRestoreCopyRefusals(t *testing.T) {
	s, copy := copied(t)
	dir := filepath.Join(s.shares, testShare, shareDataDir, "luns", "nightly", "db1")
	if err := os.Symlink(filepath.Join(s.lunDir, "db1.img"), filepath.Join(dir, "20200101T000000Z.img")); err != nil {
		t.Fatal(err)
	}
	testkit.Put(t, filepath.Join(dir, "20210101T000000Z.img"), "short")
	testkit.Put(t, filepath.Join(dir, "20210101T000000Z.json"), `{"sizeBytes":4096}`)
	with := func(old, new string) string { return strings.Replace(restoreBodyOf(copy), old, new, 1) }
	cases := []struct {
		name, method, path, body string
		status                   int
	}{
		{"no body", http.MethodPost, backupCopiesPath + "/restore", "", http.StatusBadRequest},
		{"bad name", http.MethodPost, backupCopiesPath + "/restore", with("db2", "../db2"), http.StatusBadRequest},
		{"name of a LUN", http.MethodPost, backupCopiesPath + "/restore", with("db2", "db1"), http.StatusConflict},
		{"unknown share", http.MethodPost, backupCopiesPath + "/restore", with(testShare, "homes"), http.StatusBadRequest},
		{"folder that climbs", http.MethodPost, backupCopiesPath + "/restore", with("luns/nightly", ".."), http.StatusBadRequest},
		{"LUN that climbs", http.MethodPost, backupCopiesPath + "/restore", with(`"lun":"db1"`, `"lun":".."`), http.StatusBadRequest},
		{"copy that is no copy", http.MethodPost, backupCopiesPath + "/restore", with(copy, "notes.txt"), http.StatusBadRequest},
		{"unknown copy", http.MethodPost, backupCopiesPath + "/restore", with(copy, "20190101T000000Z.img"), http.StatusNotFound},
		{"copy that is a link", http.MethodPost, backupCopiesPath + "/restore", with(copy, "20200101T000000Z.img"), http.StatusConflict},
		{"description of another image", http.MethodPost, backupCopiesPath + "/restore", with(copy, "20210101T000000Z.img"), http.StatusConflict},
		{"unknown host group", http.MethodPost, backupCopiesPath + "/restore", with(`"hostGroupIds":[]`, `"hostGroupIds":["nope"]`), http.StatusBadRequest},
		{"cancel without a restore", http.MethodPost, backupCopiesPath + "/restore/cancel", "", http.StatusConflict},
		{"copies of an unknown share", http.MethodGet, backupCopiesPath + "?share=homes&folder=luns", "", http.StatusBadRequest},
	}
	for _, c := range cases {
		if status, answer := s.send(t, c.method, c.path, c.body, nil); status != c.status {
			t.Errorf("%s: got %d %s, want %d", c.name, status, answer, c.status)
		}
	}
	s.volume.free = func(string) (int64, error) { return 1, nil }
	if status, answer := s.send(t, http.MethodPost, backupCopiesPath+"/restore", restoreBodyOf(copy), nil); status != http.StatusConflict || !strings.Contains(answer, "free space") {
		t.Errorf("restore on a full volume: got %d %s, want 409", status, answer)
	}
	s.b.jobs.Wait()
	if !reflect.DeepEqual(s.images(t), []string{snapshot.Dir, "db1.img"}) || s.restoreOf(t) != nil || len(s.lio.Ops) != 1 {
		t.Errorf("a refused restore left %v, told %+v, sent %v", s.images(t), s.restoreOf(t), s.lio.Ops)
	}
	status, answer := s.send(t, http.MethodGet, backupCopiesPath+"?share="+testShare+"&folder=luns/nightly", "", nil)
	if status != http.StatusOK || strings.Contains(answer, "20200101") || strings.Count(answer, `"copy"`) != 2 {
		t.Errorf("copies: got %d %s, want the two images and not the link", status, answer)
	}
	if status, answer := s.send(t, http.MethodGet, backupCopiesPath+"?share="+testShare+"&folder=empty", "", nil); status != http.StatusOK || answer != `{"copies":[]}` {
		t.Errorf("copies of a folder that does not exist: got %d %s", status, answer)
	}
}

// TestRestoreCopyFailures checks that a restore that fails, that LIO refuses
// or that is cancelled says so and leaves no image.
func TestRestoreCopyFailures(t *testing.T) {
	restore := backupCopiesPath + "/restore"
	ended := func(t *testing.T, s setup, state, says string) {
		t.Helper()
		s.b.jobs.Wait()
		got := s.restoreOf(t)
		if got == nil || got.State != state || !strings.Contains(got.Error, says) {
			t.Errorf("restore %+v, want %s saying %q", got, state, says)
		}
		if !reflect.DeepEqual(s.images(t), []string{snapshot.Dir, "db1.img"}) {
			t.Errorf("the restore left %v", s.images(t))
		}
	}
	t.Run("the copy cannot be read", func(t *testing.T) {
		s, copy := copied(t)
		s.b.Copy = func(_ context.Context, _, dst string, _ *atomic.Int64) error {
			testkit.Put(t, dst, "half")
			return errors.New("disk gone")
		}
		if status, answer := s.send(t, http.MethodPost, restore, restoreBodyOf(copy), nil); status != http.StatusOK {
			t.Fatalf("restore: %d %s", status, answer)
		}
		ended(t, s, backupFailed, "disk gone")
	})
	t.Run("LIO refuses the LUN", func(t *testing.T) {
		s, copy := copied(t)
		s.lio.Fail = "create_lun"
		if status, answer := s.send(t, http.MethodPost, restore, restoreBodyOf(copy), nil); status != http.StatusOK {
			t.Fatalf("restore: %d %s", status, answer)
		}
		ended(t, s, backupFailed, "rtslib refused")
	})
	t.Run("the restore is cancelled", func(t *testing.T) {
		s, copy := copied(t)
		started := make(chan struct{})
		s.b.Copy = held(started)
		if status, answer := s.send(t, http.MethodPost, restore, restoreBodyOf(copy), nil); status != http.StatusOK {
			t.Fatalf("restore: %d %s", status, answer)
		}
		<-started
		if got := s.restoreOf(t); got == nil || got.State != restoreRunning || got.CopiedBytes != 4 {
			t.Errorf("restore in progress: %+v", got)
		}
		for name, path := range map[string]string{"another restore": restore, "a backup": backupTasksPath + "/" + s.tasks(t)[0].ID + "/run"} {
			if status, answer := s.send(t, http.MethodPost, path, restoreBodyOf(copy), nil); status != http.StatusConflict {
				t.Errorf("%s during the restore: got %d %s, want 409", name, status, answer)
			}
		}
		if status, answer := s.send(t, http.MethodPost, restore+"/cancel", "", nil); status != http.StatusOK {
			t.Fatalf("cancel: %d %s", status, answer)
		}
		ended(t, s, backupCancelled, "cancelled")
	})
}

// TestBackupUnderTheReserve checks that no copy starts on a shared drive that
// is under the blocking threshold.
func TestBackupUnderTheReserve(t *testing.T) {
	s := newSetup(t)
	id := s.task(t, backupBody)
	s.reserve(9)
	status, answer := s.send(t, http.MethodPost, backupTasksPath+"/"+id+"/run", "", nil)
	if status != http.StatusConflict || !strings.Contains(answer, "stop under 10%") || len(s.copies(t)) != 0 {
		t.Errorf("run at 9%% free: got %d %s, want 409 and no copy", status, answer)
	}
}
