package iscsi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// bytesPerGB is the unit of "quota" in the Drive UI, which counts in powers of ten.
const bytesPerGB = 1e9

// lunJSON is one LUN as the Drive UI reads it. Quota is in GB, usage in bytes.
type lunJSON struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	StoragePoolID        string   `json:"storagePoolId"`
	Quota                float64  `json:"quota"`
	BackstoreUsage       int64    `json:"backstoreUsage"`
	ProvisionType        string   `json:"provisionType"`
	DataSync             string   `json:"dataSync"`
	CompressionLevel     string   `json:"compressionLevel"`
	HostGroupIDs         []string `json:"hostGroupIds"`
	ActiveHostInitiators []string `json:"activeHostInitiators"`
}

// listLUNs answers GET /api/v2/iscsi/luns.
func (a api) listLUNs(w http.ResponseWriter, _ *http.Request) {
	stores, err := a.lio.Backstores()
	if err != nil {
		web.InternalError(w, "read backstores", err)
		return
	}
	targets, err := a.lio.Targets()
	if err != nil {
		web.InternalError(w, "read targets", err)
		return
	}
	luns := []lunJSON{}
	for _, b := range stores {
		luns = append(luns, toLUN(b, targets, a.poolID))
	}
	web.WriteJSON(w, http.StatusOK, map[string][]lunJSON{"luns": luns})
}

// toLUN describes one storage object, with the host groups that export it.
func toLUN(b lio.Backstore, targets []lio.Target, poolID string) lunJSON {
	lun := lunJSON{
		ID: b.Serial, Name: b.Name, StoragePoolID: poolID,
		Quota: float64(b.SizeBytes) / bytesPerGB, BackstoreUsage: b.UsedBytes,
		ProvisionType: "thin", DataSync: "standard", CompressionLevel: "disabled",
		HostGroupIDs: []string{}, ActiveHostInitiators: []string{},
	}
	if b.UsedBytes >= b.SizeBytes {
		lun.ProvisionType = "thick"
	}
	if b.WriteCache {
		lun.DataSync = "disabled"
	}
	for _, t := range targets {
		if !slices.Contains(t.Backstores, b.Name) {
			continue
		}
		lun.HostGroupIDs = append(lun.HostGroupIDs, hostgroup.ID(t.IQN))
		for _, i := range t.Initiators {
			if i.Active {
				lun.ActiveHostInitiators = append(lun.ActiveHostInitiators, i.IQN)
			}
		}
	}
	return lun
}

const (
	sectorBytes = 512
	minQuotaGB  = 1
	maxQuotaGB  = 1e6
)

var lunNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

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

// createLUN answers POST /luns: an image file, then its LIO storage object.
func (wr *writer) createLUN(ctx context.Context, _ string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[lunRequest](body)
	if err != nil {
		return nil, err
	}
	size, err := wr.lunSize(in)
	if err != nil {
		return nil, err
	}
	state, err := wr.lio.State()
	if err != nil {
		return nil, err
	}
	for _, b := range state.Stores {
		if b.Name == in.Name {
			return nil, web.Conflict("a LUN named %q already exists", in.Name)
		}
	}
	iqns, err := targetIQNs(in.HostGroupIDs, state.Targets)
	if err != nil {
		return nil, err
	}
	file := filepath.Join(wr.lunDir, in.Name+".img")
	if err := storage.CreateImage(file, size, in.ProvisionType == "thick"); err != nil {
		return nil, err
	}
	params := map[string]any{"name": in.Name, "file": file, "size": size, "write_back": in.DataSync == "disabled", "targets": iqns}
	if err := wr.lio.Apply(ctx, "create_lun", params); err != nil {
		wr.discardImage(file)
		return nil, err
	}
	return wr.findLUN(in.Name)
}

// discardImage removes the image of a LUN whose creation failed, unless LIO
// still holds a storage object on it: removing the file would then break LIO.
func (wr *writer) discardImage(file string) {
	stores, err := wr.lio.Backstores()
	if err != nil {
		slog.Error("image kept: LIO state unreadable", "image", file, "err", err)
		return
	}
	for _, b := range stores {
		if b.File == file {
			slog.Error("image kept: a storage object still uses it", "image", file, "backstore", b.Name)
			return
		}
	}
	if err := os.Remove(file); err != nil {
		slog.Error("image left behind", "image", file, "err", err)
	}
}

// lunSize validates a LUN request and returns the size of its image in bytes.
func (wr *writer) lunSize(in lunRequest) (int64, error) {
	switch {
	case !lunNamePattern.MatchString(in.Name):
		return 0, web.BadRequest("name: 1 to 63 letters, digits, '_', '.' or '-', starting with a letter or digit")
	case in.StoragePoolID != wr.read.poolID:
		return 0, web.BadRequest("unknown storage pool %.40q", in.StoragePoolID)
	case in.ProvisionType != "thin" && in.ProvisionType != "thick":
		return 0, web.BadRequest("provisioning type must be thin or thick")
	case in.DataSync != "standard" && in.DataSync != "disabled":
		return 0, web.BadRequest("sync must be standard or disabled")
	case in.Quota < minQuotaGB || in.Quota > maxQuotaGB:
		return 0, web.BadRequest("size must be at least %d GB", minQuotaGB)
	}
	size := int64(math.Ceil(in.Quota*bytesPerGB/sectorBytes)) * sectorBytes
	if err := wr.volume.Check(wr.lunDir); err != nil {
		return 0, web.Refuse(http.StatusServiceUnavailable, "ErrUnavailable", err.Error())
	}
	free, err := wr.volume.FreeBytes(wr.lunDir)
	if err != nil {
		return 0, err
	}
	if size > free {
		return 0, web.BadRequest("not enough free space: %d bytes asked, %d free", size, free)
	}
	return size, nil
}

// targetIQNs resolves host group identifiers to the IQN of their target, each once.
func targetIQNs(ids []string, targets []lio.Target) ([]string, error) {
	iqns := []string{}
	for _, id := range ids {
		found := false
		for _, t := range targets {
			if hostgroup.ID(t.IQN) != id {
				continue
			}
			found = true
			if !slices.Contains(iqns, t.IQN) {
				iqns = append(iqns, t.IQN)
			}
		}
		if !found {
			return nil, web.BadRequest("unknown host group %.40q", id)
		}
	}
	return iqns, nil
}

// deleteLUN answers DELETE /luns/{id}: it removes the storage object, then the
// snapshots of the LUN, its image file and its snapshot schedule. Nothing of a
// deleted LUN is kept: its snapshots can no longer be restored.
func (wr *writer) deleteLUN(ctx context.Context, id string, _ json.RawMessage) (any, error) {
	state, err := wr.lio.State()
	if err != nil {
		return nil, err
	}
	found := findSerial(state.Stores, id)
	if found == nil {
		return nil, web.NotFound("LUN")
	}
	if filepath.Dir(found.File) != filepath.Clean(wr.lunDir) {
		return nil, web.Conflict("the image of %q is outside %s: remove this LUN by hand", found.Name, wr.lunDir)
	}
	for _, t := range state.Targets {
		if hosts := hostgroup.ActiveHosts(t); slices.Contains(t.Backstores, found.Name) && len(hosts) > 0 {
			return nil, web.Conflict("LUN %q is in use by %s: disconnect it first", found.Name, strings.Join(hosts, ", "))
		}
	}
	if err := checkNotHeld(*found); err != nil {
		return nil, err
	}
	if err := wr.lio.Apply(ctx, "delete_lun", map[string]any{"name": found.Name}); err != nil {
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

// findLUN returns the LUN the UI expects after a change.
func (wr *writer) findLUN(name string) (any, error) {
	state, err := wr.lio.State()
	if err != nil {
		return nil, err
	}
	for _, b := range state.Stores {
		if b.Name == name {
			return toLUN(b, state.Targets, wr.read.poolID), nil
		}
	}
	return nil, fmt.Errorf("LUN %s not found after the change", name)
}

// lunPatch is the body of PATCH /luns/{id}, with the same convention. The
// ZFS-only fields (recordSize, compressionLevel) have no effect and are not read.
type lunPatch struct {
	Name          *string   `json:"name"`
	Quota         *float64  `json:"quota"`
	ProvisionType *string   `json:"provisionType"`
	DataSync      *string   `json:"dataSync"`
	HostGroupIDs  *[]string `json:"hostGroupIds"`
}

// updateLUN answers PATCH /luns/{id}: it changes the host groups that export
// a LUN. Size, provisioning and sync are fixed when the LUN is created.
func (wr *writer) updateLUN(ctx context.Context, id string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[lunPatch](body)
	if err != nil {
		return nil, err
	}
	state, err := wr.lio.State()
	if err != nil {
		return nil, err
	}
	b := findSerial(state.Stores, id)
	if b == nil {
		return nil, web.NotFound("LUN")
	}
	if err := checkFixedLUNFields(in, toLUN(*b, state.Targets, wr.read.poolID)); err != nil {
		return nil, err
	}
	if in.HostGroupIDs != nil {
		iqns, err := lunTargets(*in.HostGroupIDs, b.Name, state.Targets)
		if err != nil {
			return nil, err
		}
		if err := wr.lio.Apply(ctx, "update_lun", map[string]any{"name": b.Name, "targets": iqns}); err != nil {
			return nil, err
		}
	}
	return wr.findLUN(b.Name)
}

// checkFixedLUNFields refuses a patch that changes what is set for good when
// a LUN is created.
func checkFixedLUNFields(in lunPatch, current lunJSON) error {
	switch {
	case in.Name != nil && *in.Name != current.Name:
		return web.BadRequest("a LUN cannot be renamed")
	case in.Quota != nil && *in.Quota != current.Quota:
		return web.BadRequest("the size of a LUN cannot be changed")
	case in.ProvisionType != nil && *in.ProvisionType != current.ProvisionType:
		return web.BadRequest("the provisioning type of a LUN cannot be changed")
	case in.DataSync != nil && *in.DataSync != current.DataSync:
		return web.BadRequest("the sync mode of a LUN cannot be changed")
	}
	return nil
}

// lunTargets resolves the host groups that must export a LUN, and refuses to
// withdraw it from a group whose hosts are connected.
func lunTargets(ids []string, name string, targets []lio.Target) ([]string, error) {
	iqns, err := targetIQNs(ids, targets)
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		hosts := hostgroup.ActiveHosts(t)
		if slices.Contains(t.Backstores, name) && !slices.Contains(iqns, t.IQN) && len(hosts) > 0 {
			return nil, web.Conflict("LUN %q is in use by %s: disconnect it first", name, strings.Join(hosts, ", "))
		}
	}
	return iqns, nil
}
