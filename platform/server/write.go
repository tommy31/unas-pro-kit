package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	helperTimeout = 60 * time.Second
	sectorBytes   = 512
	minQuotaGB    = 1
	maxQuotaGB    = 1e6
	fsIocGetFlags = 0x80086601 // FS_IOC_GETFLAGS on 64-bit Linux
	fsNoCOW       = 0x00800000 // FS_NOCOW_FL
)

var (
	lunNamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	groupNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.-]{0,62}$`)
	iqnPattern       = regexp.MustCompile(`^iqn\.[0-9]{4}-[0-9]{2}\.[a-z0-9][a-z0-9.-]*(:[a-z0-9._:-]+)?$`)
	initiatorSystems = []string{"", "vmware_esxi", "windows", "windows_failover_cluster", "linux", "macos", "citrix_hypervisor", "others"}
)

// refusal is a change the service declines, with the HTTP answer for the UI.
type refusal struct {
	status int
	code   string
	msg    string
}

// Error returns the message shown to the user.
func (r *refusal) Error() string { return r.msg }

// badRequest refuses a call whose content is not acceptable.
func badRequest(format string, args ...any) *refusal {
	return &refusal{http.StatusBadRequest, "ErrBadRequest", fmt.Sprintf(format, args...)}
}

// conflict refuses a call that the current state of LIO does not allow.
func conflict(format string, args ...any) *refusal {
	return &refusal{http.StatusConflict, "ErrConflict", fmt.Sprintf(format, args...)}
}

// notFound refuses a call on an object that does not exist.
func notFound(what string) *refusal {
	return &refusal{http.StatusNotFound, "ErrNotFound", "no " + what + " with this identifier"}
}

// changer applies one change to LIO and saves the configuration.
type changer interface {
	apply(ctx context.Context, op string, params map[string]any) error
}

// helper runs the rtslib script, one process per change.
type helper struct{ python, script string }

// apply sends the change to the script on stdin and waits at most helperTimeout.
func (h helper) apply(ctx context.Context, op string, params map[string]any) error {
	input, err := json.Marshal(map[string]any{"op": op, "params": params})
	if err != nil {
		return fmt.Errorf("encode %s: %w", op, err)
	}
	ctx, cancel := context.WithTimeout(ctx, helperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.python, "-I", "-W", "ignore", h.script)
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		log.Printf("ERROR helper %s failed: %s", op, strings.TrimSpace(stderr.String()))
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return fmt.Errorf("%s: %w: %s", op, err, lines[len(lines)-1])
	}
	return nil
}

// lunRequest is the body of POST /luns. The ZFS-only fields of the form
// (recordSize, compressionLevel) have no effect on btrfs and are not read.
type lunRequest struct {
	Name          string   `json:"name"`
	StoragePoolID string   `json:"storagePoolId"`
	Quota         float64  `json:"quota"`
	ProvisionType string   `json:"provisionType"`
	DataSync      string   `json:"dataSync"`
	HostGroupIDs  []string `json:"hostGroupIds"`
}

// hostGroupRequest is the body of POST /host-groups.
type hostGroupRequest struct {
	Name           string          `json:"name"`
	TargetIQN      string          `json:"targetIqn"`
	LunIDs         []string        `json:"lunIds"`
	Interfaces     []interfaceJSON `json:"interfaces"`
	HostInitiators []initiatorJSON `json:"hostInitiators"`
	Enabled        bool            `json:"enabled"`
}

// lioState is what LIO holds when a change is checked.
type lioState struct {
	stores  []backstore
	targets []target
}

// writer applies the changes asked by the Drive UI, one at a time.
type writer struct {
	read      api
	lio       changer
	now       func() time.Time
	lunDir    string
	roles     []string
	checkDir  func(dir string) error
	clone     func(src, dst string) error
	overwrite func(src, dst string) error
	free      func(dir string) (int64, error)
	capacity  func(dir string) (int64, error)
	reserve   spaceReserve
	alarms    *notifier
	// spaceState is the state of the LUN volume at the last look, to tell a change once.
	spaceState string
	attempts   map[string]attempt
	backups    *backups
	mu         sync.Mutex
}

// change is one operation of the API: it returns the document to answer.
type change func(ctx context.Context, id string, body json.RawMessage) (any, error)

// routes registers the changes the service can apply.
func (wr *writer) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+spaceRoute, wr.getSpace)
	mux.HandleFunc("POST "+beforeStopRoute, wr.handle(wr.snapshotBeforeStop))
	mux.HandleFunc("POST "+apiPrefix+"luns", wr.handle(wr.createLUN))
	mux.HandleFunc("PATCH "+apiPrefix+"luns/{id}", wr.handle(wr.updateLUN))
	mux.HandleFunc("DELETE "+apiPrefix+"luns/{id}", wr.handle(wr.deleteLUN))
	mux.HandleFunc("POST "+apiPrefix+"host-groups", wr.handle(wr.createHostGroup))
	mux.HandleFunc("PATCH "+apiPrefix+"host-groups/{id}", wr.handle(wr.updateHostGroup))
	mux.HandleFunc("DELETE "+apiPrefix+"host-groups/{id}", wr.handle(wr.deleteHostGroup))
	mux.HandleFunc("PATCH "+chapRoute, wr.handle(wr.setCHAP))
	wr.snapshotRoutes(mux)
	if wr.backups != nil {
		wr.backups.routes(mux)
	}
}

// handle checks who asks, then applies the change alone. The journal keeps who
// made it, its method and its path, never its body: a body can carry a secret.
func (wr *writer) handle(do change) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if err := wr.authorize(req); err != nil {
			respondError(w, req, err)
			return
		}
		body, status, err := readJSONBody(w, req)
		if err != nil {
			writeError(w, status, "ErrBadRequest", err.Error())
			return
		}
		wr.mu.Lock()
		defer wr.mu.Unlock()
		result, err := do(req.Context(), req.PathValue("id"), body)
		if err != nil {
			respondError(w, req, err)
			return
		}
		log.Printf("INFO applied %s %s user=%.64q", req.Method, req.URL.Path, req.Header.Get("X-UserId"))
		writeJSON(w, http.StatusOK, result)
	}
}

// authorize accepts a change only from an allowed role with the CSRF token of its session.
func (wr *writer) authorize(req *http.Request) error {
	role := req.Header.Get("X-UserRole")
	if !contains(wr.roles, role) {
		return &refusal{http.StatusForbidden, "ErrForbidden", fmt.Sprintf("role %.40q may not change the iSCSI configuration", role)}
	}
	expected, provided := req.Header.Get("X-Expected-Csrf-Token"), req.Header.Get("X-Provided-Csrf-Token")
	if expected == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) != 1 {
		log.Printf("WARNING CSRF check failed on %s %s (expected set: %t, provided set: %t)", req.Method, req.URL.Path, expected != "", provided != "")
		return &refusal{http.StatusForbidden, "ErrForbidden", "missing or wrong CSRF token: reload the page"}
	}
	return nil
}

// respondError answers a refusal as it is, and any other failure as a 500.
func respondError(w http.ResponseWriter, req *http.Request, err error) {
	var refused *refusal
	if errors.As(err, &refused) {
		log.Printf("INFO refused %s %s: %s", req.Method, req.URL.Path, refused.msg)
		writeError(w, refused.status, refused.code, refused.msg)
		return
	}
	internalError(w, "apply the change", err)
}

// state reads the storage objects and targets of LIO.
func (wr *writer) state() (lioState, error) {
	stores, err := wr.read.lio.backstores()
	if err != nil {
		return lioState{}, err
	}
	targets, err := wr.read.lio.targets()
	return lioState{stores: stores, targets: targets}, err
}

// createLUN answers POST /luns: an image file, then its LIO storage object.
func (wr *writer) createLUN(ctx context.Context, _ string, body json.RawMessage) (any, error) {
	var in lunRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, badRequest("body: %v", err)
	}
	size, err := wr.lunSize(in)
	if err != nil {
		return nil, err
	}
	state, err := wr.state()
	if err != nil {
		return nil, err
	}
	for _, b := range state.stores {
		if b.Name == in.Name {
			return nil, conflict("a LUN named %q already exists", in.Name)
		}
	}
	iqns, err := targetIQNs(in.HostGroupIDs, state.targets)
	if err != nil {
		return nil, err
	}
	file := filepath.Join(wr.lunDir, in.Name+".img")
	if err := createImage(file, size, in.ProvisionType == "thick"); err != nil {
		return nil, err
	}
	params := map[string]any{"name": in.Name, "file": file, "size": size, "write_back": in.DataSync == "disabled", "targets": iqns}
	if err := wr.lio.apply(ctx, "create_lun", params); err != nil {
		wr.discardImage(file)
		return nil, err
	}
	return wr.findLUN(in.Name)
}

// discardImage removes the image of a LUN whose creation failed, unless LIO
// still holds a storage object on it: removing the file would then break LIO.
func (wr *writer) discardImage(file string) {
	stores, err := wr.read.lio.backstores()
	if err != nil {
		log.Printf("ERROR image %s kept: LIO state unreadable: %v", file, err)
		return
	}
	for _, b := range stores {
		if b.File == file {
			log.Printf("ERROR image %s kept: storage object %s still uses it", file, b.Name)
			return
		}
	}
	if err := os.Remove(file); err != nil {
		log.Printf("ERROR image %s left behind: %v", file, err)
	}
}

// lunSize validates a LUN request and returns the size of its image in bytes.
func (wr *writer) lunSize(in lunRequest) (int64, error) {
	switch {
	case !lunNamePattern.MatchString(in.Name):
		return 0, badRequest("name: 1 to 63 letters, digits, '_', '.' or '-', starting with a letter or digit")
	case in.StoragePoolID != wr.read.poolID:
		return 0, badRequest("unknown storage pool %.40q", in.StoragePoolID)
	case in.ProvisionType != "thin" && in.ProvisionType != "thick":
		return 0, badRequest("provisioning type must be thin or thick")
	case in.DataSync != "standard" && in.DataSync != "disabled":
		return 0, badRequest("sync must be standard or disabled")
	case in.Quota < minQuotaGB || in.Quota > maxQuotaGB:
		return 0, badRequest("size must be at least %d GB", minQuotaGB)
	}
	size := int64(math.Ceil(in.Quota*bytesPerGB/sectorBytes)) * sectorBytes
	if err := wr.checkDir(wr.lunDir); err != nil {
		return 0, &refusal{http.StatusServiceUnavailable, "ErrUnavailable", err.Error()}
	}
	free, err := wr.free(wr.lunDir)
	if err != nil {
		return 0, err
	}
	if size > free {
		return 0, badRequest("not enough free space: %d bytes asked, %d free", size, free)
	}
	return size, nil
}

// targetIQNs resolves host group identifiers to the IQN of their target, each once.
func targetIQNs(ids []string, targets []target) ([]string, error) {
	iqns := []string{}
	for _, id := range ids {
		found := false
		for _, t := range targets {
			if hostGroupID(t.IQN) != id {
				continue
			}
			found = true
			if !contains(iqns, t.IQN) {
				iqns = append(iqns, t.IQN)
			}
		}
		if !found {
			return nil, badRequest("unknown host group %.40q", id)
		}
	}
	return iqns, nil
}

// deleteLUN answers DELETE /luns/{id}: it removes the storage object, then the
// snapshots of the LUN, its image file and its snapshot schedule. Nothing of a
// deleted LUN is kept: its snapshots can no longer be restored.
func (wr *writer) deleteLUN(ctx context.Context, id string, _ json.RawMessage) (any, error) {
	state, err := wr.state()
	if err != nil {
		return nil, err
	}
	var found *backstore
	for i := range state.stores {
		if state.stores[i].Serial == id {
			found = &state.stores[i]
		}
	}
	if found == nil {
		return nil, notFound("LUN")
	}
	if filepath.Dir(found.File) != filepath.Clean(wr.lunDir) {
		return nil, conflict("the image of %q is outside %s: remove this LUN by hand", found.Name, wr.lunDir)
	}
	for _, t := range state.targets {
		if hosts := activeHosts(t); contains(t.Backstores, found.Name) && len(hosts) > 0 {
			return nil, conflict("LUN %q is in use by %s: disconnect it first", found.Name, strings.Join(hosts, ", "))
		}
	}
	if err := checkNotHeld(*found); err != nil {
		return nil, err
	}
	if err := wr.lio.apply(ctx, "delete_lun", map[string]any{"name": found.Name}); err != nil {
		return nil, err
	}
	if _, err := removeSnapshots(*found); err != nil {
		return nil, fmt.Errorf("LUN %s removed from LIO but its image and snapshots remain: %w", found.Name, err)
	}
	if err := os.Remove(found.File); err != nil {
		return nil, fmt.Errorf("LUN %s removed from LIO but its image remains: %w", found.Name, err)
	}
	if err := wr.dropSchedule(id); err != nil {
		return nil, fmt.Errorf("LUN %s deleted but its snapshot schedule remains: %w", found.Name, err)
	}
	return struct{}{}, nil
}

// activeHosts returns the hosts that have a session open on a target.
func activeHosts(t target) []string {
	hosts := []string{}
	for _, i := range t.Initiators {
		if i.Active {
			hosts = append(hosts, i.IQN)
		}
	}
	return hosts
}

// findLUN returns the LUN the UI expects after a change.
func (wr *writer) findLUN(name string) (any, error) {
	state, err := wr.state()
	if err != nil {
		return nil, err
	}
	for _, b := range state.stores {
		if b.Name == name {
			return toLUN(b, state.targets, wr.read.poolID), nil
		}
	}
	return nil, fmt.Errorf("LUN %s not found after the change", name)
}

// createHostGroup answers POST /host-groups: one LIO target with its hosts and LUNs.
func (wr *writer) createHostGroup(ctx context.Context, _ string, body json.RawMessage) (any, error) {
	var in hostGroupRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, badRequest("body: %v", err)
	}
	state, err := wr.state()
	if err != nil {
		return nil, err
	}
	if err := checkHostGroup(in, state.targets); err != nil {
		return nil, err
	}
	if err := wr.checkInterfaces(in.Interfaces); err != nil {
		return nil, err
	}
	hosts, err := initiatorParams(in.TargetIQN, in.HostInitiators)
	if err != nil {
		return nil, err
	}
	names, err := backstoreNames(in.LunIDs, state.stores)
	if err != nil {
		return nil, err
	}
	params := map[string]any{"iqn": in.TargetIQN, "alias": in.Name, "enabled": in.Enabled, "backstores": names, "initiators": hosts}
	if err := wr.lio.apply(ctx, "create_target", params); err != nil {
		return nil, err
	}
	return wr.findHostGroup(in.TargetIQN)
}

// checkHostGroup validates the name and IQN of a new host group.
func checkHostGroup(in hostGroupRequest, targets []target) error {
	if !groupNamePattern.MatchString(in.Name) {
		return badRequest("name: 1 to 63 letters, digits, spaces, '_', '.' or '-', starting with a letter or digit")
	}
	if !iqnPattern.MatchString(in.TargetIQN) || len(in.TargetIQN) > 223 {
		return badRequest("target IQN must look like iqn.2026-12.lan.unas:name, in lower case")
	}
	for _, t := range targets {
		if t.IQN == in.TargetIQN {
			return conflict("target %s already exists", in.TargetIQN)
		}
		if t.Alias == in.Name {
			return conflict("a host group named %q already exists", in.Name)
		}
	}
	return nil
}

// checkInterfaces accepts only the full set of connected interfaces: every
// target listens on all addresses, so a subset cannot be honoured.
func (wr *writer) checkInterfaces(asked []interfaceJSON) error {
	nics, err := wr.read.nics()
	if err != nil {
		return err
	}
	want := []string{}
	for name := range nics {
		want = append(want, name)
	}
	got := []string{}
	for _, i := range asked {
		got = append(got, i.InterfaceName)
	}
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		return badRequest("this NAS serves iSCSI on all its connected interfaces: select exactly %s", strings.Join(want, ", "))
	}
	return nil
}

// initiatorParams validates the hosts allowed on a target and returns them for the helper.
func initiatorParams(targetIQN string, allowed []initiatorJSON) ([]map[string]string, error) {
	hosts := []map[string]string{}
	seen := map[string]bool{targetIQN: true}
	for _, i := range allowed {
		if !iqnPattern.MatchString(i.IQN) || len(i.IQN) > 223 {
			return nil, badRequest("host IQN %.60q must look like iqn.2026-12.lan.host:name, in lower case", i.IQN)
		}
		if seen[i.IQN] {
			return nil, badRequest("host IQN %s is used twice", i.IQN)
		}
		if !contains(initiatorSystems, i.OS) {
			return nil, badRequest("unknown operating system %.40q", i.OS)
		}
		seen[i.IQN] = true
		hosts = append(hosts, map[string]string{"iqn": i.IQN, "tag": i.OS})
	}
	return hosts, nil
}

// backstoreNames resolves LUN identifiers to the name of their storage object, each once.
func backstoreNames(ids []string, stores []backstore) ([]string, error) {
	names := []string{}
	for _, id := range ids {
		found := false
		for _, b := range stores {
			if b.Serial != id {
				continue
			}
			found = true
			if !contains(names, b.Name) {
				names = append(names, b.Name)
			}
		}
		if !found {
			return nil, badRequest("unknown LUN %.40q", id)
		}
	}
	return names, nil
}

// deleteHostGroup answers DELETE /host-groups/{id}: it removes the target, never a LUN.
func (wr *writer) deleteHostGroup(ctx context.Context, id string, _ json.RawMessage) (any, error) {
	state, err := wr.state()
	if err != nil {
		return nil, err
	}
	for _, t := range state.targets {
		if hostGroupID(t.IQN) != id {
			continue
		}
		if hosts := activeHosts(t); len(hosts) > 0 {
			return nil, conflict("host group %q is in use by %s: disconnect it first", t.Alias, strings.Join(hosts, ", "))
		}
		if err := wr.lio.apply(ctx, "delete_target", map[string]any{"iqn": t.IQN}); err != nil {
			return nil, err
		}
		return struct{}{}, nil
	}
	return nil, notFound("host group")
}

// findHostGroup returns the host group the UI expects after a change.
func (wr *writer) findHostGroup(iqn string) (any, error) {
	state, err := wr.state()
	if err != nil {
		return nil, err
	}
	nics, err := wr.read.nics()
	if err != nil {
		return nil, err
	}
	for _, t := range state.targets {
		if t.IQN == iqn {
			return toHostGroup(t, nics), nil
		}
	}
	return nil, fmt.Errorf("target %s not found after the change", iqn)
}

// createImage creates a new image file: sparse for thin, fully allocated for thick.
func createImage(path string, size int64, thick bool) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return conflict("an image named %s already exists", filepath.Base(path))
	}
	if err != nil {
		return fmt.Errorf("create image: %w", err)
	}
	defer f.Close()
	if thick {
		err = syscall.Fallocate(int(f.Fd()), 0, 0, size)
	} else {
		err = f.Truncate(size)
	}
	if err != nil {
		if removeErr := os.Remove(path); removeErr != nil {
			log.Printf("ERROR image %s left behind: %v", path, removeErr)
		}
		return fmt.Errorf("size image %s: %w", path, err)
	}
	return nil
}

// freeBytes returns the space an unprivileged write can still use in dir.
func freeBytes(dir string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, fmt.Errorf("free space of %s: %w", dir, err)
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}

// checkLUNDir verifies that dir is a mounted volume whose new files skip
// copy-on-write: an image written elsewhere would fill the system disk, and
// copy-on-write fragments a LUN on btrfs.
func checkLUNDir(dir string) error {
	var here, parent syscall.Stat_t
	if err := syscall.Stat(dir, &here); err != nil {
		return fmt.Errorf("LUN directory %s: %w", dir, err)
	}
	if err := syscall.Stat(filepath.Dir(dir), &parent); err != nil {
		return fmt.Errorf("LUN directory %s: %w", dir, err)
	}
	if here.Dev == parent.Dev {
		return fmt.Errorf("LUN directory %s is not mounted", dir)
	}
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("LUN directory %s: %w", dir, err)
	}
	defer f.Close()
	var flags int64
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), fsIocGetFlags, uintptr(unsafe.Pointer(&flags))); errno != 0 {
		return fmt.Errorf("attributes of %s: %w", dir, errno)
	}
	if flags&fsNoCOW == 0 {
		return fmt.Errorf("LUN directory %s lacks the no-copy-on-write attribute", dir)
	}
	return nil
}
