// Package lun manages the LUNs of the Drive UI. A LUN is one image file on
// the volume of the NAS and the LIO storage object that serves it.
package lun

import (
	"context"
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

// BytesPerGB is the unit of "quota" in the Drive UI, which counts in powers of ten.
const BytesPerGB = 1e9

// SectorBytes is the sector of a LUN: the size of an image is a multiple of it.
const SectorBytes = 512

const (
	minQuotaGB = 1
	maxQuotaGB = 1e6
)

// NamePattern is the form of the name of a LUN, which is also the name of its image.
var NamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

// LUN is one LUN as the Drive UI reads it. Quota is in GB, usage in bytes.
type LUN struct {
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

// Request is the body of POST /luns. The ZFS-only fields of the form
// (recordSize, compressionLevel) have no effect on btrfs and are not read.
type Request struct {
	Name          string   `json:"name"`
	StoragePoolID string   `json:"storagePoolId"`
	Quota         float64  `json:"quota"`
	ProvisionType string   `json:"provisionType"`
	DataSync      string   `json:"dataSync"`
	HostGroupIDs  []string `json:"hostGroupIds"`
}

// Patch is the body of PATCH /luns/{id}, with the same convention. The
// ZFS-only fields (recordSize, compressionLevel) have no effect and are not read.
type Patch struct {
	Name          *string   `json:"name"`
	Quota         *float64  `json:"quota"`
	ProvisionType *string   `json:"provisionType"`
	DataSync      *string   `json:"dataSync"`
	HostGroupIDs  *[]string `json:"hostGroupIds"`
}

// Volume is what a LUN asks of the volume that holds its image.
type Volume interface {
	// Check verifies that dir can hold LUN images.
	Check(dir string) error
	// FreeBytes returns the space a write can still use in dir.
	FreeBytes(dir string) (int64, error)
}

// Snapshots is what a LUN that is deleted asks of its snapshots.
type Snapshots interface {
	// CheckNotHeld refuses when something outside the NAS still counts on a snapshot of the LUN.
	CheckNotHeld(b lio.Backstore) error
	// Remove deletes every snapshot of the LUN.
	Remove(b lio.Backstore) error
	// DropSchedule forgets the snapshot schedule of the LUN with this identifier.
	DropSchedule(id string) error
}

// Service reads and changes the LUNs. A change checks LIO and applies under
// the lock of the store, which the caller holds.
type Service struct {
	LIO *lio.Store
	// PoolID is the storage pool the Drive UI knows the LUNs by.
	PoolID string
	// Dir is the directory of the images.
	Dir       string
	Volume    Volume
	Snapshots Snapshots
}

// List returns every LUN.
func (s *Service) List() ([]LUN, error) {
	stores, err := s.LIO.Backstores()
	if err != nil {
		return nil, fmt.Errorf("read backstores: %w", err)
	}
	targets, err := s.LIO.Targets()
	if err != nil {
		return nil, fmt.Errorf("read targets: %w", err)
	}
	luns := []LUN{}
	for _, b := range stores {
		luns = append(luns, Describe(b, targets, s.PoolID))
	}
	return luns, nil
}

// Describe gives one storage object as the Drive UI reads it, with the host
// groups that export it.
func Describe(b lio.Backstore, targets []lio.Target, poolID string) LUN {
	lun := LUN{
		ID: b.Serial, Name: b.Name, StoragePoolID: poolID,
		Quota: float64(b.SizeBytes) / BytesPerGB, BackstoreUsage: b.UsedBytes,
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

// Create makes an image file, then its LIO storage object.
func (s *Service) Create(ctx context.Context, in Request) (LUN, error) {
	size, err := s.size(in)
	if err != nil {
		return LUN{}, err
	}
	state, err := s.LIO.State()
	if err != nil {
		return LUN{}, err
	}
	for _, b := range state.Stores {
		if b.Name == in.Name {
			return LUN{}, web.Conflict("a LUN named %q already exists", in.Name)
		}
	}
	iqns, err := TargetIQNs(in.HostGroupIDs, state.Targets)
	if err != nil {
		return LUN{}, err
	}
	file := filepath.Join(s.Dir, in.Name+".img")
	if err := storage.CreateImage(file, size, in.ProvisionType == "thick"); err != nil {
		return LUN{}, err
	}
	params := map[string]any{"name": in.Name, "file": file, "size": size, "write_back": in.DataSync == "disabled", "targets": iqns}
	if err := s.LIO.Apply(ctx, "create_lun", params); err != nil {
		s.DiscardImage(file)
		return LUN{}, err
	}
	return s.Find(in.Name)
}

// DiscardImage removes the image of a LUN whose creation failed, unless LIO
// still holds a storage object on it: removing the file would then break LIO.
func (s *Service) DiscardImage(file string) {
	stores, err := s.LIO.Backstores()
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

// size validates a LUN request and returns the size of its image in bytes.
func (s *Service) size(in Request) (int64, error) {
	switch {
	case !NamePattern.MatchString(in.Name):
		return 0, web.BadRequest("name: 1 to 63 letters, digits, '_', '.' or '-', starting with a letter or digit")
	case in.StoragePoolID != s.PoolID:
		return 0, web.BadRequest("unknown storage pool %.40q", in.StoragePoolID)
	case in.ProvisionType != "thin" && in.ProvisionType != "thick":
		return 0, web.BadRequest("provisioning type must be thin or thick")
	case in.DataSync != "standard" && in.DataSync != "disabled":
		return 0, web.BadRequest("sync must be standard or disabled")
	case in.Quota < minQuotaGB || in.Quota > maxQuotaGB:
		return 0, web.BadRequest("size must be at least %d GB", minQuotaGB)
	}
	size := int64(math.Ceil(in.Quota*BytesPerGB/SectorBytes)) * SectorBytes
	if err := s.Volume.Check(s.Dir); err != nil {
		return 0, web.Refuse(http.StatusServiceUnavailable, "ErrUnavailable", err.Error())
	}
	free, err := s.Volume.FreeBytes(s.Dir)
	if err != nil {
		return 0, err
	}
	if size > free {
		return 0, web.BadRequest("not enough free space: %d bytes asked, %d free", size, free)
	}
	return size, nil
}

// TargetIQNs resolves host group identifiers to the IQN of their target, each once.
func TargetIQNs(ids []string, targets []lio.Target) ([]string, error) {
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

// Delete removes the storage object, then the snapshots of the LUN, its image
// file and its snapshot schedule. Nothing of a deleted LUN is kept: its
// snapshots can no longer be restored.
func (s *Service) Delete(ctx context.Context, id string) error {
	state, err := s.LIO.State()
	if err != nil {
		return err
	}
	found := lio.FindSerial(state.Stores, id)
	if found == nil {
		return web.NotFound("LUN")
	}
	if filepath.Dir(found.File) != filepath.Clean(s.Dir) {
		return web.Conflict("the image of %q is outside %s: remove this LUN by hand", found.Name, s.Dir)
	}
	for _, t := range state.Targets {
		if hosts := hostgroup.ActiveHosts(t); slices.Contains(t.Backstores, found.Name) && len(hosts) > 0 {
			return web.Conflict("LUN %q is in use by %s: disconnect it first", found.Name, strings.Join(hosts, ", "))
		}
	}
	if err := s.Snapshots.CheckNotHeld(*found); err != nil {
		return err
	}
	if err := s.LIO.Apply(ctx, "delete_lun", map[string]any{"name": found.Name}); err != nil {
		return err
	}
	if err := s.Snapshots.Remove(*found); err != nil {
		return fmt.Errorf("LUN %s removed from LIO but its image and snapshots remain: %w", found.Name, err)
	}
	if err := os.Remove(found.File); err != nil {
		return fmt.Errorf("LUN %s removed from LIO but its image remains: %w", found.Name, err)
	}
	if err := s.Snapshots.DropSchedule(id); err != nil {
		return fmt.Errorf("LUN %s deleted but its snapshot schedule remains: %w", found.Name, err)
	}
	return nil
}

// Find returns the LUN the UI expects after a change.
func (s *Service) Find(name string) (LUN, error) {
	state, err := s.LIO.State()
	if err != nil {
		return LUN{}, err
	}
	for _, b := range state.Stores {
		if b.Name == name {
			return Describe(b, state.Targets, s.PoolID), nil
		}
	}
	return LUN{}, fmt.Errorf("LUN %s not found after the change", name)
}

// Update changes the host groups that export a LUN. Size, provisioning and
// sync are fixed when the LUN is created.
func (s *Service) Update(ctx context.Context, id string, in Patch) (LUN, error) {
	state, err := s.LIO.State()
	if err != nil {
		return LUN{}, err
	}
	b := lio.FindSerial(state.Stores, id)
	if b == nil {
		return LUN{}, web.NotFound("LUN")
	}
	if err := checkFixed(in, Describe(*b, state.Targets, s.PoolID)); err != nil {
		return LUN{}, err
	}
	if in.HostGroupIDs != nil {
		iqns, err := targetsOf(*in.HostGroupIDs, b.Name, state.Targets)
		if err != nil {
			return LUN{}, err
		}
		if err := s.LIO.Apply(ctx, "update_lun", map[string]any{"name": b.Name, "targets": iqns}); err != nil {
			return LUN{}, err
		}
	}
	return s.Find(b.Name)
}

// checkFixed refuses a patch that changes what is set for good when
// a LUN is created.
func checkFixed(in Patch, current LUN) error {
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

// targetsOf resolves the host groups that must export a LUN, and refuses to
// withdraw it from a group whose hosts are connected.
func targetsOf(ids []string, name string, targets []lio.Target) ([]string, error) {
	iqns, err := TargetIQNs(ids, targets)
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
