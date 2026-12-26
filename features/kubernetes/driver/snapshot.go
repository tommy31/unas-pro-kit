package main

import (
	"context"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// snapshotIDSeparator stands between the volume and the name of a snapshot
// in its identifier: neither can hold it.
const snapshotIDSeparator = "@"

// snapshotID is the identifier Kubernetes keeps of a snapshot. It names the
// volume, because the NAS keeps a snapshot with its volume.
func snapshotID(ref snapshotRef) string {
	return ref.Volume + snapshotIDSeparator + ref.Snapshot
}

// splitSnapshotID reads a snapshot identifier, and tells whether it has the
// shape of one this driver gives or of a snapshot the NAS took by itself.
func splitSnapshotID(id string) (snapshotRef, bool) {
	volume, name, found := strings.Cut(id, snapshotIDSeparator)
	known := snapshotNamePattern.MatchString(name) || nasSnapshotPattern.MatchString(name)
	return snapshotRef{Volume: volume, Snapshot: name}, found && volumeIDPattern.MatchString(volume) && known
}

// CreateSnapshot asks the NAS for a snapshot of a volume, under the name the
// snapshotter gives. It holds what the disk held at that instant, as after a
// power cut: the pod is not told.
func (c *controllerServer) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	ref := snapshotRef{Volume: req.GetSourceVolumeId(), Snapshot: req.GetName()}
	if err := checkSnapshot(req); err != nil {
		return nil, err
	}
	if !c.locks.acquire(ref.Volume) {
		return nil, busy(ref.Volume)
	}
	defer c.locks.release(ref.Volume)
	snap, err := c.nas.createSnapshot(ctx, ref)
	if err != nil {
		return nil, nasStatus(err, codes.AlreadyExists)
	}
	if snap.Name != ref.Snapshot || snap.Volume != ref.Volume || snap.SizeBytes <= 0 || snap.CreatedAt.IsZero() {
		return nil, status.Errorf(codes.Internal, "the NAS described snapshot %s inconsistently (name %.70q, volume %.70q, %d bytes)", ref.Snapshot, snap.Name, snap.Volume, snap.SizeBytes)
	}
	return &csi.CreateSnapshotResponse{Snapshot: &csi.Snapshot{
		SnapshotId:     snapshotID(ref),
		SourceVolumeId: ref.Volume,
		SizeBytes:      snap.SizeBytes,
		CreationTime:   timestamppb.New(snap.CreatedAt),
		ReadyToUse:     true,
	}}, nil
}

// checkSnapshot validates a snapshot request and refuses any parameter of
// the VolumeSnapshotClass: the driver has none, and a misspelt one must not
// be silently ignored.
func checkSnapshot(req *csi.CreateSnapshotRequest) error {
	switch {
	case req.GetSourceVolumeId() == "":
		return status.Error(codes.InvalidArgument, "source volume id is required")
	case !volumeIDPattern.MatchString(req.GetSourceVolumeId()):
		return status.Errorf(codes.NotFound, "no volume %.80q", req.GetSourceVolumeId())
	case !snapshotNamePattern.MatchString(req.GetName()):
		return status.Errorf(codes.InvalidArgument, "snapshot name %.80q must match %s", req.GetName(), snapshotNamePattern)
	}
	for key := range req.GetParameters() {
		if !strings.HasPrefix(key, orchestratorPrefix) {
			return status.Errorf(codes.InvalidArgument, "unknown VolumeSnapshotClass parameter %.60q", key)
		}
	}
	return nil
}

// DeleteSnapshot removes a snapshot from the NAS. A snapshot that does not
// exist, or whose identifier the driver could never have given, is already
// deleted. One the NAS took by itself is refused: Kubernetes did not take it.
func (c *controllerServer) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	if req.GetSnapshotId() == "" {
		return nil, status.Error(codes.InvalidArgument, "snapshot id is required")
	}
	ref, ok := splitSnapshotID(req.GetSnapshotId())
	if !ok {
		return &csi.DeleteSnapshotResponse{}, nil
	}
	if !snapshotNamePattern.MatchString(ref.Snapshot) {
		return nil, status.Errorf(codes.FailedPrecondition, "snapshot %s was not taken by Kubernetes: delete it in Drive, and set deletionPolicy: Retain on its VolumeSnapshotContent", req.GetSnapshotId())
	}
	if !c.locks.acquire(ref.Volume) {
		return nil, busy(ref.Volume)
	}
	defer c.locks.release(ref.Volume)
	err := c.nas.deleteSnapshot(ctx, ref)
	if err != nil && !nasCodeIs(err, codeNotFound) {
		return nil, nasStatus(err, codes.FailedPrecondition)
	}
	return &csi.DeleteSnapshotResponse{}, nil
}
