package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unas-kitd/internal/health"
	"unas-kitd/internal/storage"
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

// settings are the command-line options of the service.
type settings struct {
	addr       string
	configfs   string
	poolID     string
	writeRoles string
	readRoles  string
	lunDir     string
	helper     string
	csiAddr    string
	csiToken   string
	csiIQNBase string
	s3Settings string
	s3Dir      string
	throughput string
	sharesDir  string
	spaceWarn  int
	spaceBlock int
	alarmAgent string
	unifiCore  string
	kitDir     string
}

// health returns the check of a kit installed in the directory of the settings.
func (s settings) health() *health.Checker {
	return &health.Checker{Paths: health.NASPaths(s.kitDir), Configfs: s.configfs, LunDir: s.lunDir, CheckDir: storage.CheckLUNDir}
}

// sharedDrives returns the directory that holds the Drive shared drives:
// the one the options name, else the one Drive keeps in the pool.
func (s settings) sharedDrives() string {
	if s.sharesDir != "" {
		return s.sharesDir
	}
	return filepath.Join("/volume", s.poolID, ".srv", ".unifi-drive")
}

// validate rejects the settings the service cannot run with.
func (s settings) validate() error {
	if err := loopbackAddr(s.addr); err != nil {
		return err
	}
	if err := (spaceReserve{warnPercent: s.spaceWarn, blockPercent: s.spaceBlock}).validate(); err != nil {
		return err
	}
	if !poolIDPattern.MatchString(s.poolID) {
		return fmt.Errorf("-pool-id %q is not a UUID", s.poolID)
	}
	info, err := os.Stat(s.configfs)
	if err != nil {
		return fmt.Errorf("-configfs: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("-configfs %s is not a directory", s.configfs)
	}
	readers := roleList(s.readRoles)
	if len(readers) == 0 {
		return errors.New("-read-roles is required: without a role, nobody reads the service from Drive")
	}
	for _, role := range roleList(s.writeRoles) {
		if !slices.Contains(readers, role) {
			return fmt.Errorf("-write-roles names %q, which -read-roles does not: a role that changes must read", role)
		}
	}
	if s.writeRoles == "" && s.csiAddr == "" {
		return nil
	}
	if info, err := os.Stat(s.lunDir); err != nil || !info.IsDir() {
		return fmt.Errorf("-lun-dir %q is not a directory", s.lunDir)
	}
	if info, err := os.Stat(s.helper); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("-helper %q is not a file", s.helper)
	}
	if s.csiAddr == "" {
		return nil
	}
	if !iqnBasePattern.MatchString(s.csiIQNBase) {
		return fmt.Errorf("-csi-iqn-base %q must look like iqn.2026-12.lan.unas", s.csiIQNBase)
	}
	return loopbackAddr(s.csiAddr)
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
