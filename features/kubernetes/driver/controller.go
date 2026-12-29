package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	bytesPerMiB      = 1 << 20
	defaultSizeBytes = 1 << 30

	paramPortal       = "portal"
	paramProvisioning = "provisioning"
	paramWriteCache   = "writeCache"
	// orchestratorPrefix marks the StorageClass parameters meant for the sidecars.
	orchestratorPrefix = "csi.storage.k8s.io/"
	// The claim of a new volume, as the provisioner names it with --extra-create-metadata.
	paramClaimName      = orchestratorPrefix + "pvc/name"
	paramClaimNamespace = orchestratorPrefix + "pvc/namespace"

	// annotationLUNName is where a claim names its LUN. The LUN gets that name
	// after volumePrefix, which every volume of this driver starts with.
	annotationLUNName = driverName + "/lun-name"
	volumePrefix      = "pvc-"

	contextPortal    = "portal"
	contextTargetIQN = "targetIqn"
	contextLUN       = "lun"
)

// controllerServer creates, deletes and attaches volumes by calling the NAS.
type controllerServer struct {
	csi.UnimplementedControllerServer
	nas     *nasClient
	cluster *clusterClient
	locks   *inFlight
}

// volumeParams are the StorageClass parameters of a new volume.
type volumeParams struct {
	portal     string
	thick      bool
	writeCache bool
}

// ControllerGetCapabilities announces creation, deletion, attachment and snapshots.
func (c *controllerServer) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	supported := []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
	}
	resp := &csi.ControllerGetCapabilitiesResponse{}
	for _, kind := range supported {
		resp.Capabilities = append(resp.Capabilities, &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{Rpc: &csi.ControllerServiceCapability_RPC{Type: kind}},
		})
	}
	return resp, nil
}

// CreateVolume asks the NAS for one LUN behind its own target, blank or with
// the data of a snapshot. The LUN has the name its claim asks for, or the one
// Kubernetes gave the volume. A LUN that already has that name and that size
// is taken as it is, with its data.
func (c *controllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	params, spec, err := createRequest(req)
	if err != nil {
		return nil, err
	}
	name, err := c.lunName(ctx, req)
	if err != nil {
		return nil, err
	}
	if !c.locks.acquire(name) {
		return nil, busy(name)
	}
	defer c.locks.release(name)
	vol, err := c.nas.createVolume(ctx, name, spec)
	if err != nil {
		return nil, nasStatus(err, codes.AlreadyExists)
	}
	if vol.Name != name || !validIQN(vol.TargetIQN) || vol.LUN < 0 || vol.SizeBytes < spec.SizeBytes {
		return nil, status.Errorf(codes.Internal, "the NAS described volume %s inconsistently (name %.70q, target %.230q, lun %d, %d bytes)", name, vol.Name, vol.TargetIQN, vol.LUN, vol.SizeBytes)
	}
	return &csi.CreateVolumeResponse{Volume: &csi.Volume{
		VolumeId:      vol.Name,
		CapacityBytes: vol.SizeBytes,
		ContentSource: req.GetVolumeContentSource(),
		VolumeContext: map[string]string{
			contextPortal:    params.portal,
			contextTargetIQN: vol.TargetIQN,
			contextLUN:       strconv.Itoa(vol.LUN),
		},
	}}, nil
}

// lunName returns the name of the LUN of a new volume: the one its claim asks
// for in the annotation annotationLUNName, or the name Kubernetes gave the
// volume. It refuses a name that another PersistentVolume already points to:
// two volumes on one LUN would write over each other.
func (c *controllerServer) lunName(ctx context.Context, req *csi.CreateVolumeRequest) (string, error) {
	namespace, claim := req.GetParameters()[paramClaimNamespace], req.GetParameters()[paramClaimName]
	if namespace == "" || claim == "" {
		return req.GetName(), nil
	}
	annotations, err := c.cluster.claimAnnotations(ctx, namespace, claim)
	if err != nil {
		return "", status.Errorf(codes.Unavailable, "claim %s/%s not read: %v", namespace, claim, err)
	}
	asked, named := annotations[annotationLUNName]
	if !named {
		return req.GetName(), nil
	}
	name := volumePrefix + asked
	if !volumeIDPattern.MatchString(name) {
		return "", status.Errorf(codes.InvalidArgument, "annotation %s of claim %s/%s is %.80q: once after %q, it must match %s", annotationLUNName, namespace, claim, asked, volumePrefix, volumeIDPattern)
	}
	holders, err := c.cluster.volumesOn(ctx, name)
	if err != nil {
		return "", status.Errorf(codes.Unavailable, "volumes of the cluster not read: %v", err)
	}
	for _, holder := range holders {
		if holder != req.GetName() {
			return "", status.Errorf(codes.AlreadyExists, "the LUN %s belongs to the PersistentVolume %s: delete that volume, or name another LUN in claim %s/%s", name, holder, namespace, claim)
		}
	}
	return name, nil
}

// createRequest validates a creation and returns what to ask the NAS.
func createRequest(req *csi.CreateVolumeRequest) (volumeParams, volumeSpec, error) {
	if !volumeIDPattern.MatchString(req.GetName()) {
		return volumeParams{}, volumeSpec{}, status.Errorf(codes.InvalidArgument, "volume name %.80q must match %s", req.GetName(), volumeIDPattern)
	}
	source, err := contentSource(req.GetVolumeContentSource())
	if err != nil {
		return volumeParams{}, volumeSpec{}, err
	}
	if err := checkCapabilities(req.GetVolumeCapabilities()); err != nil {
		return volumeParams{}, volumeSpec{}, err
	}
	params, err := parseParams(req.GetParameters())
	if err != nil {
		return volumeParams{}, volumeSpec{}, status.Error(codes.InvalidArgument, err.Error())
	}
	size, err := volumeSize(req.GetCapacityRange())
	if err != nil {
		return volumeParams{}, volumeSpec{}, err
	}
	return params, volumeSpec{SizeBytes: size, Thick: params.thick, WriteCache: params.writeCache, Source: source}, nil
}

// contentSource returns the snapshot a new volume starts from, or nil for a
// blank volume. A copy of another volume is not supported.
func contentSource(source *csi.VolumeContentSource) (*snapshotRef, error) {
	if source == nil {
		return nil, nil
	}
	if source.GetSnapshot() == nil {
		return nil, status.Error(codes.InvalidArgument, "a volume can be created from a snapshot, not from another volume")
	}
	ref, ok := splitSnapshotID(source.GetSnapshot().GetSnapshotId())
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no snapshot %.130q", source.GetSnapshot().GetSnapshotId())
	}
	return &ref, nil
}

// checkCapabilities refuses a request without capabilities or with one the driver cannot honour.
func checkCapabilities(capabilities []*csi.VolumeCapability) error {
	if len(capabilities) == 0 {
		return status.Error(codes.InvalidArgument, "volume capabilities are required")
	}
	for _, capability := range capabilities {
		if _, err := fileSystem(capability); err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
	}
	return nil
}

// parseParams reads the StorageClass parameters and refuses any it does not
// know: a misspelt one must not be silently ignored.
func parseParams(params map[string]string) (volumeParams, error) {
	out := volumeParams{}
	for key, value := range params {
		switch {
		case strings.HasPrefix(key, orchestratorPrefix):
		case key == paramPortal:
			out.portal = value
		case key == paramProvisioning && (value == "thin" || value == "thick"):
			out.thick = value == "thick"
		case key == paramProvisioning:
			return volumeParams{}, fmt.Errorf("parameter %s must be thin or thick, not %.20q", paramProvisioning, value)
		case key == paramWriteCache && (value == "true" || value == "false"):
			out.writeCache = value == "true"
		case key == paramWriteCache:
			return volumeParams{}, fmt.Errorf("parameter %s must be true or false, not %.20q", paramWriteCache, value)
		default:
			return volumeParams{}, fmt.Errorf("unknown StorageClass parameter %.60q", key)
		}
	}
	if out.portal == "" {
		return volumeParams{}, fmt.Errorf("StorageClass parameter %s is required", paramPortal)
	}
	if err := checkPortal(out.portal); err != nil {
		return volumeParams{}, err
	}
	return out, nil
}

// volumeSize returns the size to create: the requested one, rounded up to a
// mebibyte so that it is a whole number of sectors.
func volumeSize(asked *csi.CapacityRange) (int64, error) {
	required, limit := asked.GetRequiredBytes(), asked.GetLimitBytes()
	if required < 0 || limit < 0 {
		return 0, status.Error(codes.InvalidArgument, "capacity must not be negative")
	}
	if required == 0 {
		required = defaultSizeBytes
	}
	if required > math.MaxInt64-bytesPerMiB {
		return 0, status.Error(codes.OutOfRange, "requested capacity is too large")
	}
	size := (required + bytesPerMiB - 1) / bytesPerMiB * bytesPerMiB
	if limit > 0 && size > limit {
		return 0, status.Errorf(codes.OutOfRange, "capacity %d bytes, once rounded up to a MiB, exceeds the limit of %d bytes", size, limit)
	}
	return size, nil
}

// DeleteVolume removes the volume from the NAS. A volume that does not exist,
// or whose identifier the driver could never have given, is already deleted.
func (c *controllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	id := req.GetVolumeId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id is required")
	}
	if !volumeIDPattern.MatchString(id) {
		return &csi.DeleteVolumeResponse{}, nil
	}
	if !c.locks.acquire(id) {
		return nil, busy(id)
	}
	defer c.locks.release(id)
	err := c.nas.deleteVolume(ctx, id)
	if err != nil && !nasCodeIs(err, codeNotFound) {
		return nil, nasStatus(err, codes.FailedPrecondition)
	}
	return &csi.DeleteVolumeResponse{}, nil
}

// ControllerPublishVolume allows the initiator of one node on the target of
// the volume. It refuses when another node is still allowed: the NAS accepts
// several hosts on one target, so this refusal is what protects a
// ReadWriteOnce volume from two writers.
func (c *controllerServer) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	id, node := req.GetVolumeId(), req.GetNodeId()
	if err := checkPublish(req); err != nil {
		return nil, err
	}
	if !c.locks.acquire(id) {
		return nil, busy(id)
	}
	defer c.locks.release(id)
	vol, err := c.nas.getVolume(ctx, id)
	if err != nil {
		return nil, nasStatus(err, codes.FailedPrecondition)
	}
	for _, allowed := range vol.Initiators {
		if allowed != node {
			return nil, status.Errorf(codes.FailedPrecondition, "volume %s is still attached to %s: detach it first", id, allowed)
		}
	}
	if _, err := c.nas.addInitiator(ctx, id, node); err != nil {
		return nil, nasStatus(err, codes.FailedPrecondition)
	}
	return &csi.ControllerPublishVolumeResponse{}, nil
}

// checkPublish validates an attachment: the node identifier is the IQN of its initiator.
func checkPublish(req *csi.ControllerPublishVolumeRequest) error {
	switch {
	case req.GetVolumeId() == "":
		return status.Error(codes.InvalidArgument, "volume id is required")
	case req.GetNodeId() == "":
		return status.Error(codes.InvalidArgument, "node id is required")
	case !volumeIDPattern.MatchString(req.GetVolumeId()):
		return status.Errorf(codes.NotFound, "no volume %.80q", req.GetVolumeId())
	case !validIQN(req.GetNodeId()):
		return status.Errorf(codes.NotFound, "node id %.80q is not the IQN of an initiator", req.GetNodeId())
	}
	if _, err := fileSystem(req.GetVolumeCapability()); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

// ControllerUnpublishVolume withdraws the initiator of a node from the target.
// Without a node, every initiator is withdrawn.
func (c *controllerServer) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	id, node := req.GetVolumeId(), req.GetNodeId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id is required")
	}
	if !volumeIDPattern.MatchString(id) || (node != "" && !validIQN(node)) {
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}
	if !c.locks.acquire(id) {
		return nil, busy(id)
	}
	defer c.locks.release(id)
	nodes := []string{node}
	if node == "" {
		vol, err := c.nas.getVolume(ctx, id)
		if nasCodeIs(err, codeNotFound) {
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		if err != nil {
			return nil, nasStatus(err, codes.FailedPrecondition)
		}
		nodes = vol.Initiators
	}
	for _, iqn := range nodes {
		err := c.nas.removeInitiator(ctx, id, iqn)
		if err != nil && !nasCodeIs(err, codeNotFound) {
			return nil, nasStatus(err, codes.FailedPrecondition)
		}
	}
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// ValidateVolumeCapabilities confirms the capabilities of an existing volume when the driver supports them all.
func (c *controllerServer) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	id := req.GetVolumeId()
	if id == "" || len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume id and capabilities are required")
	}
	if !volumeIDPattern.MatchString(id) {
		return nil, status.Errorf(codes.NotFound, "no volume %.80q", id)
	}
	if _, err := c.nas.getVolume(ctx, id); err != nil {
		return nil, nasStatus(err, codes.FailedPrecondition)
	}
	for _, capability := range req.GetVolumeCapabilities() {
		if _, err := fileSystem(capability); err != nil {
			return &csi.ValidateVolumeCapabilitiesResponse{Message: err.Error()}, nil
		}
	}
	return &csi.ValidateVolumeCapabilitiesResponse{Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
		VolumeContext:      req.GetVolumeContext(),
		VolumeCapabilities: req.GetVolumeCapabilities(),
		Parameters:         req.GetParameters(),
	}}, nil
}

// busy tells the caller that another operation runs on the volume: it must retry.
func busy(id string) error {
	return status.Errorf(codes.Aborted, "another operation is running on volume %s", id)
}

// nasCodes maps the error codes of the NAS to the gRPC codes the sidecars act on.
var nasCodes = map[string]codes.Code{
	codeNotFound:    codes.NotFound,
	codeUnavailable: codes.Unavailable,
	codeBadRequest:  codes.InvalidArgument,
	codeForbidden:   codes.PermissionDenied,
	// An answer that is not from unas-kitd is a broken path to it, not a verdict.
	codeNotTheAPI: codes.Unavailable,
}

// nasStatus turns a failed call to the NAS into a gRPC error. A conflict means
// something different for each operation, so the caller names its code.
func nasStatus(err error, conflict codes.Code) error {
	var refused *nasError
	switch {
	case errors.As(err, &refused):
	case errors.Is(err, context.DeadlineExceeded):
		return status.Errorf(codes.DeadlineExceeded, "the NAS did not answer in time: %v", err)
	case errors.Is(err, context.Canceled):
		return status.Errorf(codes.Canceled, "call to the NAS cancelled: %v", err)
	default:
		return status.Errorf(codes.Unavailable, "the NAS cannot be reached: %v", err)
	}
	if strings.HasPrefix(refused.msg, outOfSpacePrefix) && (refused.code == codeBadRequest || refused.code == codeConflict) {
		return status.Error(codes.ResourceExhausted, refused.msg)
	}
	if refused.code == codeConflict {
		return status.Error(conflict, refused.msg)
	}
	if code, known := nasCodes[refused.code]; known {
		return status.Error(code, refused.Error())
	}
	return status.Error(codes.Internal, refused.Error())
}
