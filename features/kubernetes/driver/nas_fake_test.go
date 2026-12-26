package main

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakeToken is the bearer token the fake NAS accepts. It guards nothing real.
const fakeToken = "token-of-the-fake-nas"

// forcedAnswer replaces the normal answer of the fake NAS for one call.
type forcedAnswer struct {
	status int
	body   string
}

// fakeNAS implements the volume API of unas-kitd in memory, exactly as the
// driver expects it: it is the executable form of the contract.
type fakeNAS struct {
	mu      sync.Mutex
	volumes map[string]*volume
	// snapshots holds the snapshots taken for Kubernetes, by name.
	snapshots map[string]snapshot
	specs     map[string]volumeSpec
	calls     []string
	forced    map[string]forcedAnswer
	server    *httptest.Server
}

// newFakeNAS starts a fake NAS over TLS and stops it with the test.
func newFakeNAS(t *testing.T) *fakeNAS {
	t.Helper()
	f := &fakeNAS{volumes: map[string]*volume{}, snapshots: map[string]snapshot{}, specs: map[string]volumeSpec{}, forced: map[string]forcedAnswer{}}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /volumes/{name}", f.put)
	mux.HandleFunc("GET /volumes/{name}", f.get)
	mux.HandleFunc("DELETE /volumes/{name}", f.remove)
	mux.HandleFunc("PUT /volumes/{name}/snapshots/{snap}", f.snap)
	mux.HandleFunc("DELETE /volumes/{name}/snapshots/{snap}", f.unsnap)
	mux.HandleFunc("PUT /volumes/{name}/initiators/{iqn}", f.allow)
	mux.HandleFunc("DELETE /volumes/{name}/initiators/{iqn}", f.deny)
	f.server = httptest.NewTLSServer(f.guard(mux))
	t.Cleanup(f.server.Close)
	return f
}

// settings writes the certificate and the token of the fake NAS to files and
// returns the options that reach it.
func (f *fakeNAS) settings(t *testing.T) nasSettings {
	t.Helper()
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.server.Certificate().Raw})
	writeFile(t, filepath.Join(dir, "ca.crt"), string(ca))
	writeFile(t, filepath.Join(dir, "token"), fakeToken+"\n")
	return nasSettings{url: f.server.URL, tokenFile: filepath.Join(dir, "token"), caFile: filepath.Join(dir, "ca.crt")}
}

// client returns a client of the fake NAS.
func (f *fakeNAS) client(t *testing.T) *nasClient {
	t.Helper()
	c, err := newNASClient(f.settings(t))
	if err != nil {
		t.Fatalf("newNASClient: %v", err)
	}
	return c
}

// writeFile creates a file readable by its owner only.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// guard records each call, checks the bearer token and serves forced answers.
func (f *fakeNAS) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		key := req.Method + " " + req.URL.Path
		f.mu.Lock()
		f.calls = append(f.calls, key)
		forced, isForced := f.forced[key]
		f.mu.Unlock()
		if req.Header.Get("Authorization") != "Bearer "+fakeToken {
			fakeError(w, http.StatusUnauthorized, codeForbidden, "missing or wrong token")
			return
		}
		if isForced {
			w.WriteHeader(forced.status)
			_, _ = w.Write([]byte(forced.body))
			return
		}
		next.ServeHTTP(w, req)
	})
}

// force makes one call answer with the given status and body.
func (f *fakeNAS) force(call string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forced[call] = forcedAnswer{status: status, body: body}
}

// callCount returns how many calls the fake NAS received.
func (f *fakeNAS) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// stored returns a copy of a volume, and whether it exists.
func (f *fakeNAS) stored(name string) (volume, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vol, found := f.volumes[name]
	if !found {
		return volume{}, false
	}
	return *vol, true
}

// fakeError answers with the error envelope of unas-kitd.
func fakeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]map[string]string{"err": {"code": code, "msg": msg}})
}

// fakeJSON answers 200 with a JSON document.
func fakeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

// put answers PUT /volumes/{name}: create, or return the same volume again.
func (f *fakeNAS) put(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	var spec volumeSpec
	if err := json.NewDecoder(req.Body).Decode(&spec); err != nil || !volumeIDPattern.MatchString(name) || spec.SizeBytes <= 0 || spec.SizeBytes%512 != 0 {
		fakeError(w, http.StatusBadRequest, codeBadRequest, "bad volume request")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if vol, found := f.volumes[name]; found {
		if vol.SizeBytes != spec.SizeBytes {
			fakeError(w, http.StatusConflict, codeConflict, "volume "+name+" already exists with another size")
			return
		}
		fakeJSON(w, vol)
		return
	}
	if spec.Source != nil {
		source, found := f.snapshots[spec.Source.Snapshot]
		if !found || source.Volume != spec.Source.Volume {
			fakeError(w, http.StatusNotFound, codeNotFound, "no snapshot with this identifier")
			return
		}
		if source.SizeBytes != spec.SizeBytes {
			fakeError(w, http.StatusBadRequest, codeBadRequest, "a volume made from this snapshot has its size")
			return
		}
	}
	f.volumes[name] = &volume{Name: name, SizeBytes: spec.SizeBytes, TargetIQN: "iqn.2026-12.lan.unas:" + name, Initiators: []string{}, ActiveInitiators: []string{}}
	f.specs[name] = spec
	fakeJSON(w, f.volumes[name])
}

// get answers GET /volumes/{name}.
func (f *fakeNAS) get(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vol, found := f.volumes[req.PathValue("name")]
	if !found {
		fakeError(w, http.StatusNotFound, codeNotFound, "no volume with this name")
		return
	}
	fakeJSON(w, vol)
}

// remove answers DELETE /volumes/{name}: refused while a session is open.
func (f *fakeNAS) remove(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vol, found := f.volumes[req.PathValue("name")]
	if !found {
		fakeError(w, http.StatusNotFound, codeNotFound, "no volume with this name")
		return
	}
	if len(vol.ActiveInitiators) > 0 {
		fakeError(w, http.StatusConflict, codeConflict, "volume is in use: disconnect it first")
		return
	}
	for _, taken := range f.snapshots {
		if taken.Volume == vol.Name {
			fakeError(w, http.StatusConflict, codeConflict, "volume has snapshots taken by Kubernetes")
			return
		}
	}
	delete(f.volumes, vol.Name)
	fakeJSON(w, struct{}{})
}

// allow answers PUT /volumes/{name}/initiators/{iqn}: add the host once.
func (f *fakeNAS) allow(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vol, found := f.volumes[req.PathValue("name")]
	if !found {
		fakeError(w, http.StatusNotFound, codeNotFound, "no volume with this name")
		return
	}
	iqn := req.PathValue("iqn")
	if !validIQN(iqn) {
		fakeError(w, http.StatusBadRequest, codeBadRequest, "bad initiator IQN")
		return
	}
	for _, allowed := range vol.Initiators {
		if allowed == iqn {
			fakeJSON(w, vol)
			return
		}
	}
	vol.Initiators = append(vol.Initiators, iqn)
	fakeJSON(w, vol)
}

// deny answers DELETE /volumes/{name}/initiators/{iqn}: remove the host if present.
func (f *fakeNAS) deny(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vol, found := f.volumes[req.PathValue("name")]
	if !found {
		fakeError(w, http.StatusNotFound, codeNotFound, "no volume with this name")
		return
	}
	kept := []string{}
	for _, allowed := range vol.Initiators {
		if allowed != req.PathValue("iqn") {
			kept = append(kept, allowed)
		}
	}
	vol.Initiators = kept
	fakeJSON(w, vol)
}

// fakeSnapshotTime is when the fake NAS takes every snapshot.
var fakeSnapshotTime = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

// snap answers PUT /volumes/{name}/snapshots/{snap}: take the snapshot, or
// return the one already taken under that name.
func (f *fakeNAS) snap(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := req.PathValue("snap")
	vol, found := f.volumes[req.PathValue("name")]
	if !found {
		fakeError(w, http.StatusNotFound, codeNotFound, "no volume with this identifier")
		return
	}
	if !snapshotNamePattern.MatchString(name) {
		fakeError(w, http.StatusBadRequest, codeBadRequest, "bad snapshot name")
		return
	}
	taken, exists := f.snapshots[name]
	if exists && taken.Volume != vol.Name {
		fakeError(w, http.StatusConflict, codeConflict, "snapshot already exists, of volume "+taken.Volume)
		return
	}
	if !exists {
		taken = snapshot{Name: name, Volume: vol.Name, CreatedAt: fakeSnapshotTime, SizeBytes: vol.SizeBytes}
		f.snapshots[name] = taken
	}
	fakeJSON(w, taken)
}

// unsnap answers DELETE /volumes/{name}/snapshots/{snap}.
func (f *fakeNAS) unsnap(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	taken, found := f.snapshots[req.PathValue("snap")]
	if !found || taken.Volume != req.PathValue("name") {
		fakeError(w, http.StatusNotFound, codeNotFound, "no snapshot with this identifier")
		return
	}
	delete(f.snapshots, taken.Name)
	fakeJSON(w, struct{}{})
}
