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
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/thalassa-cloud/client-go/iaas"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestPublishAttachAction(t *testing.T) {
	const (
		volumeID  = "vol-1"
		machineID = "machine-1"
	)

	tests := []struct {
		name     string
		vol      *iaas.Volume
		wantDone bool
		wantSkip bool
		wantCode codes.Code
	}{
		{
			name: "already attached to the target",
			vol: &iaas.Volume{
				Status: volumeStatusAttached,
				Attachments: []iaas.VolumeAttachment{
					{AttachedToIdentity: machineID},
				},
			},
			wantDone: true,
			wantSkip: true,
		},
		{
			name: "status attaching skips the post",
			vol: &iaas.Volume{
				Status: volumeStatusAttaching,
			},
			wantSkip: true,
		},
		{
			name: "attached to another machine",
			vol: &iaas.Volume{
				Status: volumeStatusAttached,
				Attachments: []iaas.VolumeAttachment{
					{AttachedToIdentity: "machine-2"},
				},
			},
			wantCode: codes.FailedPrecondition,
		},
		{
			name: "available volume posts an attach",
			vol: &iaas.Volume{
				Status: volumeStatusAvailable,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			done, skipPost, err := publishAttachAction(volumeID, tt.vol, machineID)
			if tt.wantCode != codes.OK {
				require.Error(t, err)
				require.Equal(t, tt.wantCode, status.Code(err))
				require.ErrorContains(t, err, "wrong machine")
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.wantDone, done)
			require.Equal(t, tt.wantSkip, skipPost)
		})
	}
}

func TestUnpublishDetachAction(t *testing.T) {
	tests := []struct {
		name     string
		vol      *iaas.Volume
		wantDone bool
		wantSkip bool
	}{
		{
			name: "available with no attachments is success",
			vol: &iaas.Volume{
				Status: volumeStatusAvailable,
			},
			wantDone: true,
			wantSkip: true,
		},
		{
			name: "status detaching skips the post",
			vol: &iaas.Volume{
				Status: volumeStatusDetaching,
				Attachments: []iaas.VolumeAttachment{
					{AttachedToIdentity: "machine-1"},
				},
			},
			wantSkip: true,
		},
		{
			name: "attached volume posts a detach",
			vol: &iaas.Volume{
				Status: volumeStatusAttached,
				Attachments: []iaas.VolumeAttachment{
					{AttachedToIdentity: "machine-1"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			done, skipPost := unpublishDetachAction(tt.vol)
			require.Equal(t, tt.wantDone, done)
			require.Equal(t, tt.wantSkip, skipPost)
		})
	}
}

func TestWaitForVolume(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	attached := &iaas.Volume{
		Status: volumeStatusAttached,
		Attachments: []iaas.VolumeAttachment{
			{AttachedToIdentity: "machine-1"},
		},
	}
	attaching := &iaas.Volume{Status: volumeStatusAttaching}
	wrongMachine := &iaas.Volume{
		Status: volumeStatusAttached,
		Attachments: []iaas.VolumeAttachment{
			{AttachedToIdentity: "machine-2"},
		},
	}
	readErr := errors.New("temporary get failure")

	tests := []struct {
		name      string
		script    []volumeRead
		timeout   time.Duration
		wantCode  codes.Code
		wantCalls int
	}{
		{
			name: "status becomes attached on a later poll",
			script: []volumeRead{
				{vol: attaching},
				{vol: attaching},
				{vol: attached},
			},
			timeout:   time.Second,
			wantCalls: 3,
		},
		{
			name: "transient get errors then success",
			script: []volumeRead{
				{err: readErr},
				{err: readErr},
				{vol: attached},
			},
			timeout:   time.Second,
			wantCalls: 3,
		},
		{
			name: "timeout returns aborted",
			script: []volumeRead{
				{vol: attaching},
			},
			timeout:  30 * time.Millisecond,
			wantCode: codes.DeadlineExceeded,
		},
		{
			name: "attached to another machine during the wait",
			script: []volumeRead{
				{vol: wrongMachine},
			},
			timeout:   time.Second,
			wantCode:  codes.FailedPrecondition,
			wantCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			err := waitForVolume(context.Background(), log, func(context.Context) (*iaas.Volume, error) {
				calls++
				item := tt.script[len(tt.script)-1]
				if calls <= len(tt.script) {
					item = tt.script[calls-1]
				}
				return item.vol, item.err
			}, func(vol *iaas.Volume) (bool, error) {
				return volumeAttached("vol-1", vol, "machine-1")
			}, time.Millisecond, tt.timeout, time.Second)

			if tt.wantCalls > 0 {
				require.Equal(t, tt.wantCalls, calls)
			} else {
				require.Greater(t, calls, 0)
			}
			if tt.wantCode != codes.OK {
				require.Error(t, err)
				require.Equal(t, tt.wantCode, status.Code(err))
				if tt.wantCode == codes.DeadlineExceeded {
					require.ErrorContains(t, err, "did not reach the desired state")
				}
				return
			}
			require.NoError(t, err)
		})
	}
}

type volumeRead struct {
	vol *iaas.Volume
	err error
}
