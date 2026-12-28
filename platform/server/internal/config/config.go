// Package config holds the options of unas-kitd: what the units of the NAS
// pass on the command line, and what the service refuses to start with.
package config

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// PythonPath is the interpreter of the rtslib helper on the NAS.
const PythonPath = "/usr/bin/python3"

var (
	poolIDPattern  = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	iqnBasePattern = regexp.MustCompile(`^iqn\.[0-9]{4}-[0-9]{2}\.[a-z0-9][a-z0-9.-]*$`)
)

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
	Releases   string
	DriveAPI   string
	Psql       string
	// Version is the release the binary was built from. The command sets
	// it: it is not an option.
	Version string
}

// Register declares the options of the service on flags, with their defaults
// on the NAS, and returns where their values are once the flags are parsed.
func Register(flags *flag.FlagSet) *Config {
	c := &Config{}
	flags.StringVar(&c.Addr, "listen", "127.0.0.1:16090", "loopback address to listen on")
	flags.StringVar(&c.ConfigFS, "configfs", "/sys/kernel/config/target", "LIO configuration tree to read")
	flags.StringVar(&c.PoolID, "pool-id", "", "identifier of the Drive storage pool that holds the LUN images")
	flags.StringVar(&c.WriteRoles, "write-roles", "", "comma-separated UniFi OS roles allowed to change LIO; empty keeps the service read-only")
	flags.StringVar(&c.ReadRoles, "read-roles", "owner", "comma-separated UniFi OS roles allowed to call the service from Drive")
	flags.StringVar(&c.LunDir, "lun-dir", "/mnt/iscsi", "mounted directory that holds the LUN images")
	flags.StringVar(&c.Helper, "helper", "/persistent/unas-kit/ui/lio_apply.py", "rtslib script that applies the changes")
	flags.StringVar(&c.CSIAddr, "csi-listen", "", "loopback address of the API of the Kubernetes CSI driver; empty disables it")
	flags.StringVar(&c.CSIToken, "csi-token-file", "", "private file that holds the token of the CSI driver")
	flags.StringVar(&c.CSIIQNBase, "csi-iqn-base", "iqn.2026-12.lan.unas", "IQN prefix of the targets of the Kubernetes volumes")
	flags.StringVar(&c.S3Settings, "s3-settings", "/persistent/unas-kit/settings.env", "settings file that names the shared drive, the port and the hosts of the S3 server")
	flags.StringVar(&c.S3Dir, "s3-dir", "/persistent/unas-kit/s3", "directory where s3-install.sh keeps the certificate and the key pairs of the S3 server")
	flags.StringVar(&c.SharesDir, "shares-dir", "", "directory that holds the Drive shared drives, where the backup tasks copy the LUNs; empty names the one of the pool of -pool-id")
	flags.StringVar(&c.Throughput, "throughput-file", "", "file that keeps the iSCSI throughput of the last week across a restart; empty keeps it in memory only")
	flags.IntVar(&c.SpaceWarn, "space-warn-percent", 15, "free space of a volume, in percent, under which the pages warn")
	flags.IntVar(&c.SpaceBlock, "space-block-percent", 10, "free space of a volume, in percent, under which snapshots and backups are refused; 0 refuses nothing")
	flags.StringVar(&c.AlarmAgent, "alarm-manager", "http://127.0.0.1:11010", "internal API of the Alarm Manager of UniFi OS, told when a backup or a snapshot fails or the volume fills up; empty tells nothing")
	flags.StringVar(&c.UnifiCore, "unifi-core", "http://127.0.0.1:11081", "internal API of UniFi OS that sends the push of an alarm")
	flags.StringVar(&c.KitDir, "kit-dir", "/persistent/unas-kit", "directory of the kit on the NAS, whose modules, saved targets and versions the health check reads; empty skips the check")
	flags.StringVar(&c.DriveAPI, "drive-api", "http://127.0.0.1:16080", "internal API of Drive, asked how it shows the iSCSI events of its System Logs")
	flags.StringVar(&c.Psql, "psql", "/usr/bin/psql", "psql of the NAS, which adds to the System Logs of Drive what changes a LUN or a host group; empty writes nothing there")
	flags.StringVar(&c.Releases, "releases-url", "https://api.github.com/repos/tommy31/unas-pro-kit/releases/latest", "HTTPS address that describes the latest release of the kit, asked a few times a day to tell when an update exists; empty asks nothing")
	return c
}

// Roles returns the roles an option names, none when it is empty.
func Roles(option string) []string {
	if option == "" {
		return nil
	}
	return strings.Split(option, ",")
}

// Writes reports whether the service changes LIO: for a role of Drive or for the CSI driver.
func (c Config) Writes() bool {
	return c.WriteRoles != "" || c.CSIAddr != ""
}

// SharedDrives returns the directory that holds the Drive shared drives:
// the one the options name, else the one Drive keeps in the pool.
func (c Config) SharedDrives() string {
	if c.SharesDir != "" {
		return c.SharesDir
	}
	return filepath.Join("/volume", c.PoolID, ".srv", ".unifi-drive")
}

// Validate rejects the options the service cannot run with.
func (c Config) Validate() error {
	if err := loopbackAddr(c.Addr); err != nil {
		return err
	}
	if c.SpaceBlock < 0 || c.SpaceWarn > 90 || c.SpaceBlock > c.SpaceWarn {
		return fmt.Errorf("-space-block-percent %d and -space-warn-percent %d: want 0 <= block <= warn <= 90", c.SpaceBlock, c.SpaceWarn)
	}
	if c.Releases != "" && !strings.HasPrefix(c.Releases, "https://") {
		return fmt.Errorf("-releases-url %q is not an HTTPS address", c.Releases)
	}
	if !poolIDPattern.MatchString(c.PoolID) {
		return fmt.Errorf("-pool-id %q is not a UUID", c.PoolID)
	}
	if info, err := os.Stat(c.ConfigFS); err != nil {
		return fmt.Errorf("-configfs: %w", err)
	} else if !info.IsDir() {
		return fmt.Errorf("-configfs %s is not a directory", c.ConfigFS)
	}
	if err := c.validateRoles(); err != nil {
		return err
	}
	if !c.Writes() {
		return nil
	}
	return c.validateWrites()
}

// validateRoles rejects roles that could change the service without reading it.
func (c Config) validateRoles() error {
	readers := Roles(c.ReadRoles)
	if len(readers) == 0 {
		return errors.New("-read-roles is required: without a role, nobody reads the service from Drive")
	}
	for _, role := range Roles(c.WriteRoles) {
		if !slices.Contains(readers, role) {
			return fmt.Errorf("-write-roles names %q, which -read-roles does not: a role that changes must read", role)
		}
	}
	return nil
}

// validateWrites rejects what a service that changes LIO cannot run with.
func (c Config) validateWrites() error {
	if info, err := os.Stat(c.LunDir); err != nil || !info.IsDir() {
		return fmt.Errorf("-lun-dir %q is not a directory", c.LunDir)
	}
	if info, err := os.Stat(c.Helper); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("-helper %q is not a file", c.Helper)
	}
	if c.CSIAddr == "" {
		return nil
	}
	if !iqnBasePattern.MatchString(c.CSIIQNBase) {
		return fmt.Errorf("-csi-iqn-base %q must look like iqn.2026-12.lan.unas", c.CSIIQNBase)
	}
	return loopbackAddr(c.CSIAddr)
}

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
