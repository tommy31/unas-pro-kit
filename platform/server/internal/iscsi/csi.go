package iscsi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	csiPrefix      = "/csi/v1/"
	minVolumeBytes = 1 << 20
	maxVolumeBytes = 1e15
	// volumeLUN is the number of the only LUN of a volume target.
	volumeLUN = 0
	// csiWriteTimeout covers the two helper runs of a volume creation.
	csiWriteTimeout = 2*lio.HelperTimeout + 30*time.Second
)

var (
	// The token of the driver only reaches objects named like the volumes of
	// the Kubernetes provisioner: it cannot touch what was created in Drive.
	volumeNamePattern = regexp.MustCompile(`^pvc-[a-z0-9-]{1,59}$`)
	tokenPattern      = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{32,512}$`)
)

// volumeJSON is one Kubernetes volume: an image, its storage object and a
// target of its own, which exports it as its only LUN.
type volumeJSON struct {
	Name             string   `json:"name"`
	SizeBytes        int64    `json:"sizeBytes"`
	TargetIQN        string   `json:"targetIqn"`
	LUN              int      `json:"lun"`
	Initiators       []string `json:"initiators"`
	ActiveInitiators []string `json:"activeInitiators"`
}

// volumeRequest is the body of PUT /volumes/{name}. With a source, the
// volume starts with the data of a snapshot and not blank.
type volumeRequest struct {
	SizeBytes  int64         `json:"sizeBytes"`
	Thick      bool          `json:"thick"`
	WriteCache bool          `json:"writeCache"`
	Source     *volumeSource `json:"source,omitempty"`
}

// csiAPI answers the Kubernetes CSI driver. It shares the writer of the Drive
// API, so that the two never change LIO at the same time.
type csiAPI struct {
	wr    *writer
	base  string
	token []byte
}

// volumeChange is one operation of the CSI API: it returns the document to answer.
type volumeChange func(ctx context.Context, req *http.Request, body json.RawMessage) (any, error)

// loadToken reads the token the CSI driver must present. The file must be
// private: whoever reads it can create and delete volumes.
func loadToken(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("-csi-token-file: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("-csi-token-file %s must be readable by its owner only (chmod 600)", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("-csi-token-file: %w", err)
	}
	token := bytes.TrimSpace(raw)
	if !tokenPattern.Match(token) {
		return nil, fmt.Errorf("-csi-token-file %s must hold 32 to 512 letters, digits or ._~+/=- characters", path)
	}
	return token, nil
}

// newCSIServer builds the HTTP server of the CSI API. Every call needs the token.
func newCSIServer(addr string, c csiAPI) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+csiPrefix+"volumes/{name}", c.getVolume)
	mux.HandleFunc("PUT "+csiPrefix+"volumes/{name}", c.handle(c.putVolume))
	mux.HandleFunc("DELETE "+csiPrefix+"volumes/{name}", c.handle(c.deleteVolume))
	mux.HandleFunc("PUT "+csiPrefix+"volumes/{name}/snapshots/{snap}", c.handle(c.putSnapshot))
	mux.HandleFunc("DELETE "+csiPrefix+"volumes/{name}/snapshots/{snap}", c.handle(c.deleteSnapshot))
	mux.HandleFunc("PUT "+csiPrefix+"volumes/{name}/initiators/{iqn}", c.handle(c.changeInitiator(true)))
	mux.HandleFunc("DELETE "+csiPrefix+"volumes/{name}/initiators/{iqn}", c.handle(c.changeInitiator(false)))
	return &http.Server{
		Addr:              addr,
		Handler:           c.requireToken(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      csiWriteTimeout,
		IdleTimeout:       60 * time.Second,
	}
}

// requireToken refuses calls that do not carry the token of the driver.
func (c csiAPI) requireToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		given, found := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		if !found || subtle.ConstantTimeCompare([]byte(given), c.token) != 1 {
			slog.Warn("CSI call refused: missing or wrong token", "method", req.Method, "path", web.Clip(req.URL.Path, 80))
			web.WriteError(w, http.StatusUnauthorized, "ErrForbidden", "missing or wrong token")
			return
		}
		next.ServeHTTP(w, req)
	})
}

// handle applies the call alone.
func (c csiAPI) handle(do volumeChange) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		body, status, err := web.ReadJSONBody(w, req)
		if err != nil {
			web.WriteError(w, status, "ErrBadRequest", err.Error())
			return
		}
		c.wr.lio.Lock()
		defer c.wr.lio.Unlock()
		result, err := do(req.Context(), req, body)
		if err != nil {
			web.RespondError(w, req, err)
			return
		}
		slog.Info("applied", "method", req.Method, "path", req.URL.Path)
		web.WriteJSON(w, http.StatusOK, result)
	}
}

// targetIQN returns the IQN of the target of a volume.
func (c csiAPI) targetIQN(name string) string { return c.base + ":" + name }

// findStore returns the storage object with the given name, if LIO holds it.
func findStore(stores []lio.Backstore, name string) *lio.Backstore {
	for i := range stores {
		if stores[i].Name == name {
			return &stores[i]
		}
	}
	return nil
}

// findSerial returns the storage object with the given identifier, the one
// the Drive API names a LUN by, if LIO holds it.
func findSerial(stores []lio.Backstore, id string) *lio.Backstore {
	for i := range stores {
		if stores[i].Serial == id {
			return &stores[i]
		}
	}
	return nil
}

// findTarget returns the target with the given IQN, if LIO holds it.
func findTarget(targets []lio.Target, iqn string) *lio.Target {
	for i := range targets {
		if targets[i].IQN == iqn {
			return &targets[i]
		}
	}
	return nil
}

// volume describes a volume from the live state of LIO.
func (c csiAPI) volume(name string) (volumeJSON, error) {
	state, err := c.wr.lio.State()
	if err != nil {
		return volumeJSON{}, err
	}
	store := findStore(state.Stores, name)
	if store == nil {
		return volumeJSON{}, web.NotFound("volume")
	}
	v := volumeJSON{
		Name: name, SizeBytes: store.SizeBytes, TargetIQN: c.targetIQN(name), LUN: volumeLUN,
		Initiators: []string{}, ActiveInitiators: []string{},
	}
	if t := findTarget(state.Targets, v.TargetIQN); t != nil {
		for _, i := range t.Initiators {
			v.Initiators = append(v.Initiators, i.IQN)
		}
		v.ActiveInitiators = hostgroup.ActiveHosts(*t)
	}
	return v, nil
}

// getVolume answers GET /volumes/{name}.
func (c csiAPI) getVolume(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	if !volumeNamePattern.MatchString(name) {
		web.RespondError(w, req, badVolumeName())
		return
	}
	v, err := c.volume(name)
	if err != nil {
		web.RespondError(w, req, err)
		return
	}
	web.WriteJSON(w, http.StatusOK, v)
}

// badVolumeName refuses a name outside the ones reserved for Kubernetes volumes.
func badVolumeName() *web.Refusal {
	return web.BadRequest("volume name: 'pvc-' followed by 1 to 59 lower-case letters, digits or '-'")
}

// checkVolume validates the name and the request of a new volume.
func checkVolume(name string, in volumeRequest) error {
	switch {
	case !volumeNamePattern.MatchString(name):
		return badVolumeName()
	case in.SizeBytes < minVolumeBytes || in.SizeBytes > maxVolumeBytes:
		return web.BadRequest("sizeBytes must be between %d and %d", minVolumeBytes, int64(maxVolumeBytes))
	case in.SizeBytes%sectorBytes != 0:
		return web.BadRequest("sizeBytes must be a multiple of %d", sectorBytes)
	}
	return nil
}

// putVolume answers PUT /volumes/{name}: it creates what is missing of the
// volume, so that a call repeated after a failure completes it.
func (c csiAPI) putVolume(ctx context.Context, req *http.Request, body json.RawMessage) (any, error) {
	name := req.PathValue("name")
	in, err := web.DecodeBody[volumeRequest](body)
	if err != nil {
		return nil, err
	}
	if err := checkVolume(name, in); err != nil {
		return nil, err
	}
	state, err := c.wr.lio.State()
	if err != nil {
		return nil, err
	}
	if store := findStore(state.Stores, name); store == nil {
		if err := c.createStore(ctx, name, in); err != nil {
			return nil, err
		}
	} else if store.SizeBytes != in.SizeBytes {
		return nil, web.Conflict("volume %q already exists with %d bytes", name, store.SizeBytes)
	}
	if findTarget(state.Targets, c.targetIQN(name)) == nil {
		params := map[string]any{
			"iqn": c.targetIQN(name), "alias": name, "enabled": true,
			"backstores": []string{name}, "initiators": []map[string]string{},
		}
		if err := c.wr.lio.Apply(ctx, "create_target", params); err != nil {
			return nil, err
		}
	}
	return c.volume(name)
}

// createStore creates the image of a volume, blank or from a snapshot, and
// its LIO storage object.
func (c csiAPI) createStore(ctx context.Context, name string, in volumeRequest) error {
	dir := c.wr.lunDir
	if err := c.wr.volume.Check(dir); err != nil {
		return web.Refuse(http.StatusServiceUnavailable, "ErrUnavailable", err.Error())
	}
	file := filepath.Join(dir, name+".img")
	var err error
	if in.Source != nil {
		err = c.imageFromSnapshot(file, in)
	} else {
		err = blankImage(file, in)
	}
	if err != nil {
		return err
	}
	params := map[string]any{"name": name, "file": file, "size": in.SizeBytes, "write_back": in.WriteCache, "targets": []string{}}
	if err := c.wr.lio.Apply(ctx, "create_lun", params); err != nil {
		c.wr.discardImage(file)
		return err
	}
	return nil
}

// blankImage creates the empty image of a new volume, if the pool has room.
func blankImage(file string, in volumeRequest) error {
	free, err := storage.FreeBytes(filepath.Dir(file))
	if err != nil {
		return err
	}
	if in.SizeBytes > free {
		return web.BadRequest("not enough free space: %d bytes asked, %d free", in.SizeBytes, free)
	}
	return storage.CreateImage(file, in.SizeBytes, in.Thick)
}

// deleteVolume answers DELETE /volumes/{name}: the target, then the storage
// object and its image. A volume left half-made by a failure is removed too.
// A volume whose snapshots the cluster still holds is refused whole.
func (c csiAPI) deleteVolume(ctx context.Context, req *http.Request, _ json.RawMessage) (any, error) {
	name := req.PathValue("name")
	if !volumeNamePattern.MatchString(name) {
		return nil, badVolumeName()
	}
	state, err := c.wr.lio.State()
	if err != nil {
		return nil, err
	}
	t, store := findTarget(state.Targets, c.targetIQN(name)), findStore(state.Stores, name)
	if t == nil && store == nil {
		return nil, web.NotFound("volume")
	}
	if store != nil {
		if err := checkNotHeld(*store); err != nil {
			return nil, err
		}
	}
	if t != nil {
		if hosts := hostgroup.ActiveHosts(*t); len(hosts) > 0 {
			return nil, web.Conflict("volume %q is in use by %s: disconnect it first", name, strings.Join(hosts, ", "))
		}
		if err := c.wr.lio.Apply(ctx, "delete_target", map[string]any{"iqn": t.IQN}); err != nil {
			return nil, err
		}
	}
	if store == nil {
		return struct{}{}, nil
	}
	return c.wr.deleteLUN(ctx, store.Serial, nil)
}

// changeInitiator answers PUT and DELETE /volumes/{name}/initiators/{iqn}: it
// allows one more host on a volume, or stops allowing it. Removing a host
// closes its session: this is what fences a node that Kubernetes detaches.
func (c csiAPI) changeInitiator(allow bool) volumeChange {
	return func(ctx context.Context, req *http.Request, _ json.RawMessage) (any, error) {
		name, iqn := req.PathValue("name"), req.PathValue("iqn")
		if !volumeNamePattern.MatchString(name) {
			return nil, badVolumeName()
		}
		if !hostgroup.IQNPattern.MatchString(iqn) || len(iqn) > 223 || iqn == c.targetIQN(name) {
			return nil, web.BadRequest("host IQN %.60q must look like iqn.2026-12.lan.host:name, in lower case", iqn)
		}
		state, err := c.wr.lio.State()
		if err != nil {
			return nil, err
		}
		t := findTarget(state.Targets, c.targetIQN(name))
		if t == nil {
			return nil, web.NotFound("volume")
		}
		hosts, allowed := hostsWithout(t.Initiators, iqn)
		if allow == allowed {
			return c.volume(name)
		}
		if allow {
			hosts = append(hosts, map[string]string{"iqn": iqn, "tag": "linux"})
		}
		if err := c.wr.lio.Apply(ctx, "update_target", map[string]any{"iqn": t.IQN, "initiators": hosts}); err != nil {
			return nil, err
		}
		return c.volume(name)
	}
}

// hostsWithout returns the hosts of a target for the helper, leaving one out,
// and tells whether that one was among them.
func hostsWithout(initiators []lio.Initiator, iqn string) ([]map[string]string, bool) {
	hosts, found := []map[string]string{}, false
	for _, i := range initiators {
		if i.IQN == iqn {
			found = true
			continue
		}
		hosts = append(hosts, map[string]string{"iqn": i.IQN, "tag": i.Tag})
	}
	return hosts, found
}
