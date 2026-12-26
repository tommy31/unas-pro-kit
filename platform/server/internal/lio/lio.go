// Package lio reads the live state of the Linux iSCSI target (LIO) from
// configfs, and changes it through the rtslib helper of the kit.
package lio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

const (
	SerialPrefix    = "T10 VPD Unit Serial Number: "
	NoSessionPrefix = "No active iSCSI Session"
	PortalGroup     = "tpgt_1"
	UnsetAuth       = "NULL" // what LIO shows for a CHAP attribute that holds nothing
)

// Backstore is one fileio storage object of LIO, with the size of its image file.
type Backstore struct {
	Name       string
	File       string
	Serial     string
	SizeBytes  int64
	UsedBytes  int64
	WriteCache bool
}

// Initiator is one host allowed on a target, and whether it has a session open.
type Initiator struct {
	IQN    string
	Tag    string
	Active bool
}

// Target is one iSCSI target of LIO, read from its first portal group.
type Target struct {
	IQN        string
	Alias      string
	Enabled    bool
	Portals    []string
	Backstores []string
	Initiators []Initiator
	CHAP       bool
	CHAPUser   string
}

// Reader reads the live LIO configuration from configfs. It never writes.
type Reader struct{ Root string }

// ReadTrimmed returns the content of a configfs attribute without its line end.
func ReadTrimmed(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// dirNames returns the sorted names of the sub-directories of dir.
func dirNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// Backstores lists every fileio storage object.
func (r Reader) Backstores() ([]Backstore, error) {
	paths, err := filepath.Glob(filepath.Join(r.Root, "core", "fileio_*", "*", "udev_path"))
	if err != nil {
		return nil, fmt.Errorf("list backstores: %w", err)
	}
	sort.Strings(paths)
	list := []Backstore{}
	for _, p := range paths {
		b, err := readBackstore(filepath.Dir(p))
		if err != nil {
			return nil, fmt.Errorf("backstore %s: %w", filepath.Base(filepath.Dir(p)), err)
		}
		list = append(list, b)
	}
	return list, nil
}

// readBackstore reads one storage object and measures its image file.
func readBackstore(dir string) (Backstore, error) {
	b := Backstore{Name: filepath.Base(dir)}
	var err error
	if b.File, err = ReadTrimmed(filepath.Join(dir, "udev_path")); err != nil {
		return b, err
	}
	serial, err := ReadTrimmed(filepath.Join(dir, "wwn", "vpd_unit_serial"))
	if err != nil {
		return b, err
	}
	if !strings.HasPrefix(serial, SerialPrefix) || len(serial) == len(SerialPrefix) {
		return b, fmt.Errorf("unexpected unit serial %q", serial)
	}
	b.Serial = strings.TrimPrefix(serial, SerialPrefix)
	cache, err := ReadTrimmed(filepath.Join(dir, "attrib", "emulate_write_cache"))
	if err != nil {
		return b, err
	}
	b.WriteCache = cache == "1"
	info, err := os.Stat(b.File)
	if err != nil {
		return b, fmt.Errorf("image file: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return b, fmt.Errorf("image file %s: no block count", b.File)
	}
	b.SizeBytes, b.UsedBytes = info.Size(), int64(stat.Blocks)*512
	return b, nil
}

// Targets lists every iSCSI target.
func (r Reader) Targets() ([]Target, error) {
	names, err := dirNames(filepath.Join(r.Root, "iscsi"))
	if err != nil {
		return nil, fmt.Errorf("list targets: %w", err)
	}
	list := []Target{}
	for _, name := range names {
		if name == "discovery_auth" {
			continue
		}
		t, err := readTarget(filepath.Join(r.Root, "iscsi", name))
		if err != nil {
			return nil, fmt.Errorf("target %s: %w", name, err)
		}
		list = append(list, t)
	}
	return list, nil
}

// readTarget reads the first portal group of one target.
func readTarget(dir string) (Target, error) {
	t := Target{IQN: filepath.Base(dir)}
	tpg := filepath.Join(dir, PortalGroup)
	enabled, err := ReadTrimmed(filepath.Join(tpg, "enable"))
	if err != nil {
		return t, err
	}
	t.Enabled = enabled == "1"
	if t.Alias, err = ReadTrimmed(filepath.Join(tpg, "param", "TargetAlias")); err != nil {
		return t, err
	}
	if t.Portals, err = dirNames(filepath.Join(tpg, "np")); err != nil {
		return t, err
	}
	if t.Backstores, err = mappedBackstores(tpg); err != nil {
		return t, err
	}
	if t.Initiators, err = readInitiators(filepath.Join(tpg, "acls")); err != nil {
		return t, err
	}
	t.CHAP, t.CHAPUser, err = readCHAP(tpg)
	return t, err
}

// readCHAP tells whether a portal group requires CHAP, and with which user
// name. The secret is never read.
func readCHAP(tpg string) (bool, string, error) {
	required, err := ReadTrimmed(filepath.Join(tpg, "attrib", "authentication"))
	if err != nil {
		return false, "", err
	}
	user, err := ReadTrimmed(filepath.Join(tpg, "auth", "userid"))
	if err != nil {
		return false, "", err
	}
	if user == UnsetAuth {
		user = ""
	}
	return required == "1", user, nil
}

// mappedBackstores returns the names of the storage objects exported by a portal group.
func mappedBackstores(tpg string) ([]string, error) {
	links, err := filepath.Glob(filepath.Join(tpg, "lun", "lun_*", "*"))
	if err != nil {
		return nil, fmt.Errorf("list luns: %w", err)
	}
	names := []string{}
	for _, link := range links {
		dest, err := os.Readlink(link)
		if err != nil {
			continue // a lun directory also holds plain attribute files
		}
		names = append(names, filepath.Base(dest))
	}
	sort.Strings(names)
	return names, nil
}

// readInitiators reads the access list of a portal group.
func readInitiators(acls string) ([]Initiator, error) {
	names, err := dirNames(acls)
	if err != nil {
		return nil, err
	}
	list := []Initiator{}
	for _, name := range names {
		tag, err := ReadTrimmed(filepath.Join(acls, name, "tag"))
		if err != nil {
			return nil, err
		}
		info, err := ReadTrimmed(filepath.Join(acls, name, "info"))
		if err != nil {
			return nil, err
		}
		list = append(list, Initiator{IQN: name, Tag: tag, Active: !strings.HasPrefix(info, NoSessionPrefix)})
	}
	return list, nil
}

// SessionStats is where LIO keeps the counters of the session of a host.
const SessionStats = "fabric_statistics/iscsi_sess_stats"

// Counters are the bytes one iSCSI session has carried since it opened:
// Read by the host, and written by it.
type Counters struct{ Read, Write uint64 }

// SessionCounters returns the counters of every open session, by the
// directory of its host on its target. A host without a session has empty
// Counters and is left out.
func (l Reader) SessionCounters() (map[string]Counters, error) {
	sent, err := filepath.Glob(filepath.Join(l.Root, "iscsi", "*", PortalGroup, "acls", "*", SessionStats, "txdata_octs"))
	if err != nil {
		return nil, fmt.Errorf("list the session counters: %w", err)
	}
	found := map[string]Counters{}
	for _, path := range sent {
		host := filepath.Dir(path)
		// The target sends what the host reads, and receives what it writes.
		read, open, err := readCounter(path)
		if err != nil {
			return nil, err
		}
		if !open {
			continue
		}
		write, open, err := readCounter(filepath.Join(host, "rxdata_octs"))
		if err != nil {
			return nil, err
		}
		if !open {
			continue // the session closed between the two reads
		}
		found[host] = Counters{Read: read, Write: write}
	}
	return found, nil
}

// readCounter reads one session counter. It tells whether the session is
// open: LIO gives an empty counter for a host without a session.
func readCounter(path string) (value uint64, open bool, err error) {
	text, err := ReadTrimmed(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil // the host was removed since it was listed
	}
	if err != nil {
		return 0, false, fmt.Errorf("read the session counter: %w", err)
	}
	if text == "" {
		return 0, false, nil
	}
	value, err = strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("session counter %s holds %q, not a number of bytes", path, text)
	}
	return value, true, nil
}
