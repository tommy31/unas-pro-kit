package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
	utilexec "k8s.io/utils/exec"
)

const (
	deviceDir       = "/dev/disk/by-path"
	deviceWait      = 30 * time.Second
	devicePoll      = 500 * time.Millisecond
	rollbackTimeout = 90 * time.Second
	maxLUN          = 255
	mountDirMode    = 0o750
)

// nodeServer logs the host initiator in to the target of a volume and mounts its disk.
type nodeServer struct {
	csi.UnimplementedNodeServer
	nodeID     string
	iscsi      iscsiadm
	mounter    *mount.SafeFormatAndMount
	stateDir   string
	deviceDir  string
	deviceWait time.Duration
	devicePoll time.Duration
	locks      *inFlight
}

// staging is a validated NodeStageVolume request.
type staging struct {
	id      string
	path    string
	fsType  string
	flags   []string
	session session
}

// newNode builds the node service of this host. It fails when the host has no
// initiator name: the node would register with an identity the NAS cannot allow.
func newNode(s settings) (*nodeServer, error) {
	iqn, err := readInitiatorName(filepath.Join(s.chrootDir, s.initiatorNameFile))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("-state-dir: %w", err)
	}
	return &nodeServer{
		nodeID:     iqn,
		iscsi:      iscsiadm{chrootDir: s.chrootDir, path: s.iscsiadmPath, cmd: osCommand{}},
		mounter:    mount.NewSafeFormatAndMount(mount.New(""), utilexec.New()),
		stateDir:   s.stateDir,
		deviceDir:  deviceDir,
		deviceWait: deviceWait,
		devicePoll: devicePoll,
		locks:      newInFlight(),
	}, nil
}

// NodeGetInfo identifies the node by the IQN of its initiator: it is what the
// controller must allow on the NAS to attach a volume here.
func (n *nodeServer) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: n.nodeID}, nil
}

// NodeGetCapabilities announces the staging step, where the iSCSI session lives.
func (n *nodeServer) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{Capabilities: []*csi.NodeServiceCapability{{
		Type: &csi.NodeServiceCapability_Rpc{Rpc: &csi.NodeServiceCapability_RPC{Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME}},
	}}}, nil
}

// NodeStageVolume opens the session of the volume and mounts its disk on the staging path.
func (n *nodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	st, err := stageRequest(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !n.locks.acquire(st.id) {
		return nil, busy(st.id)
	}
	defer n.locks.release(st.id)
	if err := os.MkdirAll(st.path, mountDirMode); err != nil {
		return nil, status.Errorf(codes.Internal, "create staging path: %v", err)
	}
	mounted, err := n.mounter.IsMountPoint(st.path)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "check staging path: %v", err)
	}
	if mounted {
		return &csi.NodeStageVolumeResponse{}, nil
	}
	if err := n.saveState(st.id, st.session); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := n.attach(ctx, st); err != nil {
		return nil, n.rollback(ctx, st, err)
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

// stageRequest validates a staging request and the volume context the controller wrote.
func stageRequest(req *csi.NodeStageVolumeRequest) (staging, error) {
	if !volumeIDPattern.MatchString(req.GetVolumeId()) {
		return staging{}, fmt.Errorf("volume id %.80q must match %s", req.GetVolumeId(), volumeIDPattern)
	}
	if err := checkMountPath("staging path", req.GetStagingTargetPath()); err != nil {
		return staging{}, err
	}
	fsType, err := fileSystem(req.GetVolumeCapability())
	if err != nil {
		return staging{}, err
	}
	s, err := sessionFromContext(req.GetVolumeContext())
	if err != nil {
		return staging{}, err
	}
	return staging{
		id: req.GetVolumeId(), path: req.GetStagingTargetPath(), fsType: fsType,
		flags: mountFlags(fsType, req.GetVolumeCapability().GetMount().GetMountFlags()), session: s,
	}, nil
}

// mountFlags returns the options to mount a volume with. A volume made from
// a snapshot keeps the file system identifier of its source, and XFS refuses
// to mount two with the same one on a node unless told not to compare them.
func mountFlags(fsType string, asked []string) []string {
	if fsType != "xfs" || slices.Contains(asked, "nouuid") {
		return asked
	}
	return append(slices.Clone(asked), "nouuid")
}

// sessionFromContext reads the portal, target and LUN of a volume from its context.
func sessionFromContext(volumeContext map[string]string) (session, error) {
	s := session{Portal: volumeContext[contextPortal], TargetIQN: volumeContext[contextTargetIQN]}
	if err := checkSession(s); err != nil {
		return session{}, err
	}
	lun, err := strconv.Atoi(volumeContext[contextLUN])
	if err != nil || lun < 0 || lun > maxLUN {
		return session{}, fmt.Errorf("volume context %s %.20q must be a number from 0 to %d", contextLUN, volumeContext[contextLUN], maxLUN)
	}
	s.LUN = lun
	return s, nil
}

// checkSession validates the portal, target and LUN of a session, whether it
// comes from a request or from a state file.
func checkSession(s session) error {
	if err := checkPortal(s.Portal); err != nil {
		return err
	}
	if !validIQN(s.TargetIQN) {
		return fmt.Errorf("target %.80q is not a valid IQN", s.TargetIQN)
	}
	if s.LUN < 0 || s.LUN > maxLUN {
		return fmt.Errorf("LUN %d must be from 0 to %d", s.LUN, maxLUN)
	}
	return nil
}

// attach logs in, waits for the disk, then formats it if it is blank and mounts it.
func (n *nodeServer) attach(ctx context.Context, st staging) error {
	if err := n.iscsi.login(ctx, st.session); err != nil {
		return err
	}
	device, err := n.waitForDevice(ctx, st.session)
	if err != nil {
		return err
	}
	if err := n.mounter.FormatAndMount(device, st.path, st.fsType, st.flags); err != nil {
		return fmt.Errorf("mount %s on %s: %w", device, st.path, err)
	}
	return nil
}

// rollback closes the session of a staging that failed. The kubelet takes this
// failure as "nothing staged" and will not ask to unstage, so the session
// would otherwise stay open on a volume this node no longer uses.
func (n *nodeServer) rollback(ctx context.Context, st staging, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	if err := n.detach(ctx, st.id, st.session); err != nil {
		log.Printf("ERROR volume %s: staging failed and its session could not be closed: %v", st.id, err)
		return status.Errorf(codes.Internal, "%v; then closing the session failed: %v", cause, err)
	}
	return status.Error(codes.Internal, cause.Error())
}

// detach logs out of the target of a volume, then forgets its state.
func (n *nodeServer) detach(ctx context.Context, id string, s session) error {
	if err := n.iscsi.logout(ctx, s); err != nil {
		return err
	}
	if err := os.Remove(n.statePath(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove state of volume %s: %w", id, err)
	}
	return nil
}

// waitForDevice returns the disk udev names after the session, once it exists.
func (n *nodeServer) waitForDevice(ctx context.Context, s session) (string, error) {
	link := filepath.Join(n.deviceDir, fmt.Sprintf("ip-%s-iscsi-%s-lun-%d", s.Portal, s.TargetIQN, s.LUN))
	ctx, cancel := context.WithTimeout(ctx, n.deviceWait)
	defer cancel()
	ticker := time.NewTicker(n.devicePoll)
	defer ticker.Stop()
	for {
		device, err := filepath.EvalSymlinks(link)
		if err == nil {
			return device, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("resolve %s: %w", link, err)
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("disk %s did not appear within %s: %w", link, n.deviceWait, ctx.Err())
		case <-ticker.C:
		}
	}
}

// NodeUnstageVolume unmounts the staging path, then closes the session
// recorded for the volume. Without a record there is nothing left to close.
func (n *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	id := req.GetVolumeId()
	if !volumeIDPattern.MatchString(id) {
		return nil, status.Errorf(codes.InvalidArgument, "volume id %.80q must match %s", id, volumeIDPattern)
	}
	if err := checkMountPath("staging path", req.GetStagingTargetPath()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !n.locks.acquire(id) {
		return nil, busy(id)
	}
	defer n.locks.release(id)
	if err := mount.CleanupMountPoint(req.GetStagingTargetPath(), n.mounter, true); err != nil {
		return nil, status.Errorf(codes.Internal, "unmount staging path: %v", err)
	}
	s, found, err := n.loadState(id)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !found {
		return &csi.NodeUnstageVolumeResponse{}, nil
	}
	if err := n.detach(ctx, id, s); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume binds the staged file system into the directory of one pod.
func (n *nodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	id, target := req.GetVolumeId(), req.GetTargetPath()
	if err := checkPublishRequest(req); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !n.locks.acquire(id) {
		return nil, busy(id)
	}
	defer n.locks.release(id)
	if err := os.MkdirAll(target, mountDirMode); err != nil {
		return nil, status.Errorf(codes.Internal, "create target path: %v", err)
	}
	mounted, err := n.mounter.IsMountPoint(target)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "check target path: %v", err)
	}
	if mounted {
		return &csi.NodePublishVolumeResponse{}, nil
	}
	options := []string{"bind"}
	if req.GetReadonly() {
		options = append(options, "ro")
	}
	if err := n.mounter.Mount(req.GetStagingTargetPath(), target, "", options); err != nil {
		return nil, status.Errorf(codes.Internal, "bind %s on %s: %v", req.GetStagingTargetPath(), target, err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

// checkPublishRequest validates the identifier, paths and capability of a publication.
func checkPublishRequest(req *csi.NodePublishVolumeRequest) error {
	if !volumeIDPattern.MatchString(req.GetVolumeId()) {
		return fmt.Errorf("volume id %.80q must match %s", req.GetVolumeId(), volumeIDPattern)
	}
	if err := checkMountPath("staging path", req.GetStagingTargetPath()); err != nil {
		return err
	}
	if err := checkMountPath("target path", req.GetTargetPath()); err != nil {
		return err
	}
	_, err := fileSystem(req.GetVolumeCapability())
	return err
}

// NodeUnpublishVolume unmounts the directory of the pod and removes it.
func (n *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	id := req.GetVolumeId()
	if !volumeIDPattern.MatchString(id) {
		return nil, status.Errorf(codes.InvalidArgument, "volume id %.80q must match %s", id, volumeIDPattern)
	}
	if err := checkMountPath("target path", req.GetTargetPath()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !n.locks.acquire(id) {
		return nil, busy(id)
	}
	defer n.locks.release(id)
	if err := mount.CleanupMountPoint(req.GetTargetPath(), n.mounter, true); err != nil {
		return nil, status.Errorf(codes.Internal, "unmount target path: %v", err)
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}
