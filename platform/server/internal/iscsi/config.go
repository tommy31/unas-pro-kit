package iscsi

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/health"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
)

// loopbackAddr rejects any listen address that is not a loopback IP: the
// service trusts the X-UserId header, which only the local nginx may set.
func loopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen address %q is not a loopback IP", addr)
	}
	return nil
}

// Config are the command-line options of the service.
type Config struct {
	Addr       string
	ConfigFS   string
	PoolID     string
	WriteRoles string
	ReadRoles  string
	LunDir     string
	Helper     string
	CSIAddr    string
	CSIToken   string
	CSIIQNBase string
	S3Settings string
	S3Dir      string
	Throughput string
	SharesDir  string
	SpaceWarn  int
	SpaceBlock int
	AlarmAgent string
	UnifiCore  string
	KitDir     string
}

// Health returns the check of a kit installed in the directory of the settings.
func (s Config) Health() *health.Checker {
	return &health.Checker{Paths: health.NASPaths(s.KitDir), Configfs: s.ConfigFS, LunDir: s.LunDir, CheckDir: storage.CheckLUNDir}
}

// sharedDrives returns the directory that holds the Drive shared drives:
// the one the options name, else the one Drive keeps in the pool.
func (s Config) sharedDrives() string {
	if s.SharesDir != "" {
		return s.SharesDir
	}
	return filepath.Join("/volume", s.PoolID, ".srv", ".unifi-drive")
}

// validate rejects the settings the service cannot run with.
func (s Config) validate() error {
	if err := loopbackAddr(s.Addr); err != nil {
		return err
	}
	if err := (spaceReserve{warnPercent: s.SpaceWarn, blockPercent: s.SpaceBlock}).validate(); err != nil {
		return err
	}
	if !poolIDPattern.MatchString(s.PoolID) {
		return fmt.Errorf("-pool-id %q is not a UUID", s.PoolID)
	}
	info, err := os.Stat(s.ConfigFS)
	if err != nil {
		return fmt.Errorf("-configfs: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("-configfs %s is not a directory", s.ConfigFS)
	}
	readers := roleList(s.ReadRoles)
	if len(readers) == 0 {
		return errors.New("-read-roles is required: without a role, nobody reads the service from Drive")
	}
	for _, role := range roleList(s.WriteRoles) {
		if !slices.Contains(readers, role) {
			return fmt.Errorf("-write-roles names %q, which -read-roles does not: a role that changes must read", role)
		}
	}
	if s.WriteRoles == "" && s.CSIAddr == "" {
		return nil
	}
	if info, err := os.Stat(s.LunDir); err != nil || !info.IsDir() {
		return fmt.Errorf("-lun-dir %q is not a directory", s.LunDir)
	}
	if info, err := os.Stat(s.Helper); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("-helper %q is not a file", s.Helper)
	}
	if s.CSIAddr == "" {
		return nil
	}
	if !iqnBasePattern.MatchString(s.CSIIQNBase) {
		return fmt.Errorf("-csi-iqn-base %q must look like iqn.2026-12.lan.unas", s.CSIIQNBase)
	}
	return loopbackAddr(s.CSIAddr)
}

// roleList returns the roles an option names, none when it is empty.
func roleList(option string) []string {
	if option == "" {
		return nil
	}
	return strings.Split(option, ",")
}

// pythonPath is the interpreter of the rtslib helper on the NAS.
const pythonPath = "/usr/bin/python3"

var poolIDPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
