/*
Copyright 2025 Thalassa Cloud

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/thalassa-cloud/client-go/filters"
	"github.com/thalassa-cloud/client-go/iaas"
	"github.com/thalassa-cloud/client-go/pkg/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	volumeStatusAttached  = "attached"
	volumeStatusAttaching = "attaching"
	volumeStatusAvailable = "available"
	volumeStatusDetaching = "detaching"

	// volumeWaitInterval is the gap between volume status reads.
	volumeWaitInterval = time.Second
	// volumeWaitTimeout is the longest a single publish or unpublish call waits
	// for the volume to reach the desired state.
	volumeWaitTimeout = 60 * time.Second
	// volumeGetTimeout bounds one GetVolume call so a hung read cannot consume
	// the whole wait.
	volumeGetTimeout = 5 * time.Second
)

// ControllerPublishVolume attaches the given volume to the node
func (d *Driver) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume Volume ID must be provided")
	}

	if req.NodeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume Node ID must be provided")
	}

	if req.VolumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume Volume capability must be provided")
	}

	if req.Readonly {
		return nil, status.Error(codes.InvalidArgument, "read only volumes are not supported")
	}

	log := d.log.With("volume_id", req.VolumeId, "node_id", req.NodeId, "method", "controller_publish_volume")
	log.Info("controller publish volume called")

	// check if volume exist before trying to attach it
	vol, err := d.iaas.GetVolume(ctx, req.VolumeId)
	if err != nil {
		if client.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "volume %q does not exist", req.VolumeId)
		}
		return nil, err
	}

	if d.kubeConfig != "" {
		// we construct a kubernetes client to get the node name
		providerID, err := d.getNodeMachineIdentity(ctx, req.NodeId)
		if err != nil {
			return nil, err
		}
		req.NodeId = providerID
	}

	// nodeName := req.NodeId
	// convert nodeName to provider id, as that is the machine identity we can use in the API

	attachToIdentity := req.NodeId

	// check if machine exist before trying to attach the volume to the machine
	machines, err := d.iaas.ListMachines(ctx, &iaas.ListMachinesRequest{
		Filters: []filters.Filter{
			&filters.FilterKeyValue{
				Key:   filters.FilterRegion,
				Value: d.region,
			},
			&filters.FilterKeyValue{
				Key:   filters.FilterVpcIdentity,
				Value: d.vpc,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	found := false
	for _, machine := range machines {
		if machine.Name == req.NodeId || machine.Identity == req.NodeId || machine.Slug == req.NodeId {
			attachToIdentity = machine.Identity
			found = true
			break
		}
	}
	if !found {
		return nil, status.Errorf(codes.NotFound, "machine %q does not exist", req.NodeId)
	}

	done, skipPost, err := publishAttachAction(req.VolumeId, vol, attachToIdentity)
	if err != nil {
		return nil, err
	}
	if done {
		log.Info("volume is already attached")
		return &csi.ControllerPublishVolumeResponse{
			PublishContext: map[string]string{
				d.publishInfoVolumeName: vol.Name,
			},
		}, nil
	}

	if skipPost {
		log.Info("volume attach already in progress")
	} else {
		// attach the volume to the correct node
		_, err = d.iaas.AttachVolume(ctx, req.VolumeId, iaas.AttachVolumeRequest{
			ResourceIdentity: attachToIdentity,
			ResourceType:     "cloud_virtual_machine",
		})
		if err != nil {
			if client.IsNotFound(err) {
				return nil, status.Errorf(codes.NotFound, "machine %q does not exist", attachToIdentity)
			}
			return nil, err
		}
	}

	log.Info("waiting until volume is attached")
	if err := waitForVolume(ctx, log, func(ctx context.Context) (*iaas.Volume, error) {
		return d.iaas.GetVolume(ctx, req.VolumeId)
	}, func(current *iaas.Volume) (bool, error) {
		return volumeAttached(req.VolumeId, current, attachToIdentity)
	}, volumeWaitInterval, volumeWaitTimeout, volumeGetTimeout); err != nil {
		return nil, err
	}

	log.Info("volume was attached")
	return &csi.ControllerPublishVolumeResponse{
		PublishContext: map[string]string{
			d.publishInfoVolumeName: vol.Name,
		},
	}, nil
}

// ControllerUnpublishVolume deattaches the given volume from the node
func (d *Driver) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerUnpublishVolume Volume ID must be provided")
	}

	log := d.log.With("volume_id", req.VolumeId, "node_id", req.NodeId, "method", "controller_unpublish_volume")
	log.Info("controller unpublish volume called")

	// check if volume exist before trying to detach it
	currentVolume, err := d.iaas.GetVolume(ctx, req.VolumeId)
	if err != nil {
		if client.IsNotFound(err) {
			log.Info("assuming volume is detached because it does not exist")
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		return nil, err
	}

	done, skipPost := unpublishDetachAction(currentVolume)
	if done {
		log.With("volume_id", req.VolumeId).Warn("volume is not attached to any machine")
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}

	if d.kubeConfig != "" {
		// we construct a kubernetes client to get the node name
		providerID, err := d.getNodeMachineIdentity(ctx, req.NodeId)
		if err != nil {
			// If we can't resolve the node ID, log the error but continue
			// This might happen if the node was deleted or doesn't exist
			log.With("error", err).Warn("failed to resolve node ID to machine identity, continuing with original node ID")
		} else {
			req.NodeId = providerID
		}
	}

	// nodeName := req.NodeId
	// convert nodeName to provider id, as that is the machine identity we can use in the API
	// We need to do this, because we currently have no other way to determine the provider id for the node (no metadata service exposed atm)

	attachToIdentity := req.NodeId
	// check if machine exists before trying to detach the volume from the machine
	_, err = d.iaas.GetMachine(ctx, attachToIdentity)
	if err != nil {
		if client.IsNotFound(err) {
			// fallback to the node name
			machines, err := d.iaas.ListMachines(ctx, &iaas.ListMachinesRequest{
				Filters: []filters.Filter{
					&filters.FilterKeyValue{
						Key:   filters.FilterRegion,
						Value: d.region,
					},
					&filters.FilterKeyValue{
						Key:   filters.FilterVpcIdentity,
						Value: d.vpc,
					},
				},
			})
			if err != nil {
				return nil, fmt.Errorf("failed to list machines: %w", err)
			}
			found := false
			for _, machine := range machines {
				if machine.Name == req.NodeId || machine.Identity == req.NodeId || machine.Slug == req.NodeId {
					attachToIdentity = machine.Identity
					found = true
					break
				}
			}
			if !found {
				log.With("node_id", req.NodeId).Warn("machine not found, assuming volume is detached")
				return &csi.ControllerUnpublishVolumeResponse{}, nil
			}
		} else {
			return nil, fmt.Errorf("failed to get machine: %w", err)
		}
	}

	if skipPost {
		log.Info("volume detach already in progress")
	} else if err = d.iaas.DetachVolume(ctx, req.VolumeId, iaas.DetachVolumeRequest{
		ResourceIdentity: attachToIdentity,
		ResourceType:     "cloud_virtual_machine",
	}); err != nil {
		if client.IsNotFound(err) {
			log.With("error", err).Warn("failed to detach volume, assuming volume is detached")
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		return nil, err
	}

	log.Info("waiting until volume is detached")
	if err := waitForVolume(ctx, log, func(ctx context.Context) (*iaas.Volume, error) {
		vol, err := d.iaas.GetVolume(ctx, req.VolumeId)
		if err != nil {
			if client.IsNotFound(err) {
				log.With("error", err).Warn("volume returned not found, assuming volume is deleted and detached")
				return &iaas.Volume{Identity: req.VolumeId, Status: volumeStatusAvailable}, nil
			}
			return nil, err
		}
		return vol, nil
	}, func(current *iaas.Volume) (bool, error) {
		return volumeDetached(current), nil
	}, volumeWaitInterval, volumeWaitTimeout, volumeGetTimeout); err != nil {
		return nil, err
	}

	log.Info("volume was detached")
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// publishAttachAction decides whether ControllerPublishVolume must call the
// attach API. done means the volume is already attached to machineID.
// skipPost means an attach is already in progress and the caller only polls.
func publishAttachAction(volumeID string, vol *iaas.Volume, machineID string) (done bool, skipPost bool, err error) {
	if vol == nil {
		return false, false, nil
	}

	for _, attachment := range vol.Attachments {
		if attachment.AttachedToIdentity == machineID {
			return true, true, nil
		}
	}

	for _, attachment := range vol.Attachments {
		if attachment.AttachedToIdentity != "" && attachment.AttachedToIdentity != machineID {
			return false, false, status.Errorf(codes.FailedPrecondition, "volume %q is attached to the wrong machine (%q), detach the volume to fix it", volumeID, attachment.AttachedToIdentity)
		}
	}

	if strings.EqualFold(vol.Status, volumeStatusAttaching) {
		return false, true, nil
	}

	return false, false, nil
}

// unpublishDetachAction decides whether ControllerUnpublishVolume must call the
// detach API. done means the volume is already available and has no attachments.
// skipPost means a detach is already in progress and the caller only polls.
func unpublishDetachAction(vol *iaas.Volume) (done bool, skipPost bool) {
	if vol != nil && len(vol.Attachments) == 0 && strings.EqualFold(vol.Status, volumeStatusAvailable) {
		return true, true
	}
	if vol != nil && strings.EqualFold(vol.Status, volumeStatusDetaching) {
		return false, true
	}
	return false, false
}

// volumeAttached reports whether vol is attached to machineID.
// A volume attached to a different machine is a FailedPrecondition.
func volumeAttached(volumeID string, vol *iaas.Volume, machineID string) (bool, error) {
	if vol == nil {
		return false, nil
	}

	for _, attachment := range vol.Attachments {
		if attachment.AttachedToIdentity == machineID && strings.EqualFold(vol.Status, volumeStatusAttached) {
			return true, nil
		}
	}

	for _, attachment := range vol.Attachments {
		if attachment.AttachedToIdentity != "" && attachment.AttachedToIdentity != machineID {
			return false, status.Errorf(codes.FailedPrecondition, "volume %q is attached to the wrong machine (%q), detach the volume to fix it", volumeID, attachment.AttachedToIdentity)
		}
	}

	return false, nil
}

// volumeDetached reports whether vol is available and has no attachments.
func volumeDetached(vol *iaas.Volume) bool {
	return vol != nil && len(vol.Attachments) == 0 && strings.EqualFold(vol.Status, volumeStatusAvailable)
}

// waitForVolume polls get until ready returns true, ready returns an error, or
// timeout elapses. A failed get is logged and retried. Each get uses its own
// deadline of getTimeout so one slow read cannot use the whole timeout.
// timeout with the volume still in progress returns codes.DeadlineExceeded.
func waitForVolume(ctx context.Context, log *slog.Logger, get func(context.Context) (*iaas.Volume, error), ready func(*iaas.Volume) (bool, error), interval, timeout, getTimeout time.Duration) error {
	if interval <= 0 {
		interval = volumeWaitInterval
	}
	if timeout <= 0 {
		timeout = volumeWaitTimeout
	}
	if getTimeout <= 0 {
		getTimeout = volumeGetTimeout
	}

	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return status.Errorf(codes.DeadlineExceeded, "volume did not reach the desired state within %s", timeout)
		}

		callTimeout := min(getTimeout, remaining)

		getCtx, cancel := context.WithTimeout(ctx, callTimeout)
		vol, err := get(getCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return status.FromContextError(ctx.Err()).Err()
			}
			if log != nil {
				log.Warn("failed to get volume while waiting for the desired state", "error", err)
			}
		} else {
			done, readyErr := ready(vol)
			if readyErr != nil {
				return readyErr
			}
			if done {
				return nil
			}
			if log != nil && vol != nil {
				log.Info("volume status", "status", vol.Status)
			}
		}

		remaining = time.Until(deadline)
		if remaining <= 0 {
			return status.Errorf(codes.DeadlineExceeded, "volume did not reach the desired state within %s", timeout)
		}

		sleep := interval
		if sleep > remaining {
			sleep = remaining
		}

		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return status.FromContextError(ctx.Err()).Err()
		case <-timer.C:
		}
	}
}
