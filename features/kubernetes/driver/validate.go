package main

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

const (
	maxIQNLength      = 223
	defaultFileSystem = "ext4"
)

var (
	// volumeIDPattern is the only shape of name the NAS accepts from this driver:
	// its token can touch nothing else, and the name is safe in a path or an IQN.
	volumeIDPattern = regexp.MustCompile(`^pvc-[a-z0-9-]{1,59}$`)
	// snapshotNamePattern is the name the snapshotter gives to a snapshot it
	// asks for, and nasSnapshotPattern the identifier of one the NAS took by
	// itself, which a VolumeSnapshotContent written by hand may point to.
	snapshotNamePattern = regexp.MustCompile(`^snapshot-[a-z0-9-]{1,59}$`)
	nasSnapshotPattern  = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z(-auto|-stop)?$`)
	iqnPattern          = regexp.MustCompile(`^iqn\.[0-9]{4}-[0-9]{2}\.[a-z0-9][a-z0-9.-]*(:[a-z0-9._:-]+)?$`)
)

// validIQN reports whether name is an iSCSI qualified name the NAS accepts.
func validIQN(name string) bool {
	return len(name) <= maxIQNLength && iqnPattern.MatchString(name)
}

// checkPortal accepts only a canonical IPv4 address and port: udev names the
// disk after the address of the session, so any other spelling would never match.
func checkPortal(portal string) error {
	host, port, err := net.SplitHostPort(portal)
	if err != nil {
		return fmt.Errorf("portal %q must look like 192.168.1.106:3260", portal)
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil || ip.To4().String() != host {
		return fmt.Errorf("portal %q: the host must be an IPv4 address", portal)
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 || strconv.Itoa(number) != port {
		return fmt.Errorf("portal %q: the port must be a number from 1 to 65535", portal)
	}
	return nil
}

// fileSystem validates what a pod asks of a volume and returns the file system
// to mount it with.
func fileSystem(capability *csi.VolumeCapability) (string, error) {
	if capability == nil {
		return "", errors.New("a volume capability is required")
	}
	mounted := capability.GetMount()
	if mounted == nil {
		return "", errors.New("only mounted file systems are supported, not raw block volumes")
	}
	if mode := capability.GetAccessMode().GetMode(); mode != csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER {
		return "", fmt.Errorf("access mode %s is not supported: a LUN is attached to one node (ReadWriteOnce)", mode)
	}
	switch mounted.GetFsType() {
	case "":
		return defaultFileSystem, nil
	case "ext4", "xfs":
		return mounted.GetFsType(), nil
	}
	return "", fmt.Errorf("file system %.20q is not supported: use ext4 or xfs", mounted.GetFsType())
}

// checkMountPath accepts only the absolute, clean paths the kubelet gives.
func checkMountPath(what, path string) error {
	if path == "" {
		return fmt.Errorf("%s is required", what)
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("%s %q must be an absolute, clean path", what, path)
	}
	return nil
}
