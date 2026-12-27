package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/moby/sys/mountinfo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTopMount(t *testing.T) {
	mounts := []*mountinfo.Info{
		{ID: 30, Parent: 20, Mountpoint: "/a"},
		{ID: 1, Parent: 0, Mountpoint: "/"},
		{ID: 20, Parent: 1, Mountpoint: "/a"},
		{ID: 40, Parent: 30, Mountpoint: "/a/sub"},
	}
	if m, err := topMount(mounts, "/a/"); err != nil || m == nil || m.ID != 30 {
		t.Errorf("top of /a = %+v, want ID 30", m)
	}
	if m, err := topMount(mounts, "/b"); err != nil || m != nil {
		t.Errorf("top of /b = %+v, want none", m)
	}
}

func at(path string, minor int) *mountinfo.Info {
	return &mountinfo.Info{ID: 100 + minor, Parent: 1, Major: 259, Minor: minor, Root: "/", Mountpoint: path}
}

// The mock device is 259:4.
func TestNodeStageVolume_Repeated(t *testing.T) {
	tests := []struct {
		name        string
		mounts      []*mountinfo.Info
		listErr     error
		wantCode    codes.Code
		wantMount   bool
		wantUnmount bool
	}{
		{name: "first time", wantMount: true},
		{name: "already staged", mounts: []*mountinfo.Info{at(heldStaging, 4)}},
		{name: "old device there", mounts: []*mountinfo.Info{at(heldStaging, 9)}, wantMount: true, wantUnmount: true},
		{name: "mount table unreadable", listErr: errors.New("timed out"), wantCode: codes.Internal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeMounts(t, tt.mounts, tt.listErr)
			mounter := &mockMounter{}
			connector := &mockNVMEConnector{devicePath: "/dev/nvme4n1"}
			_, err := heldNodeServer(mounter, connector).NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
				VolumeId:          heldVolumeID,
				StagingTargetPath: heldStaging,
				VolumeCapability:  createFilesystemVolumeCapability(),
				VolumeContext: map[string]string{
					"nqn": "nqn.2000-02.com.mikrotik:" + heldVolumeID, "nvmeAddress": "198.51.100.20", "nvmePort": "4420",
				},
			})
			if status.Code(err) != tt.wantCode {
				t.Fatalf("err = %v, want code %v", err, tt.wantCode)
			}
			if mounter.mountCalled != tt.wantMount || mounter.formatCalled != tt.wantMount || mounter.unmountCalled != tt.wantUnmount {
				t.Errorf("mount %v format %v unmount %v; want mount and format %v, unmount %v",
					mounter.mountCalled, mounter.formatCalled, mounter.unmountCalled, tt.wantMount, tt.wantUnmount)
			}
			if connector.disconnectCalled {
				t.Error("the device must stay connected: pods may be using it")
			}
		})
	}
}

func TestNodePublishVolume_Repeated(t *testing.T) {
	tests := []struct {
		name        string
		mounts      []*mountinfo.Info
		listErr     error
		wantCode    codes.Code
		wantMount   bool
		wantUnmount bool
	}{
		{name: "first time", mounts: []*mountinfo.Info{at(heldStaging, 4)}, wantMount: true},
		{name: "already published", mounts: []*mountinfo.Info{at(heldStaging, 4), at(heldPublish, 4)}},
		{name: "old device there", mounts: []*mountinfo.Info{at(heldStaging, 4), at(heldPublish, 9)}, wantMount: true, wantUnmount: true},
		{name: "mount table unreadable", listErr: errors.New("timed out"), wantCode: codes.Internal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeMounts(t, tt.mounts, tt.listErr)
			mounter := &mockMounter{isLikelyMounted: true}
			_, err := heldNodeServer(mounter, &mockNVMEConnector{}).NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
				VolumeId:          heldVolumeID,
				StagingTargetPath: heldStaging,
				TargetPath:        heldPublish,
				VolumeCapability:  createFilesystemVolumeCapability(),
			})
			if status.Code(err) != tt.wantCode {
				t.Fatalf("err = %v, want code %v", err, tt.wantCode)
			}
			if mounter.mountCalled != tt.wantMount || mounter.unmountCalled != tt.wantUnmount {
				t.Errorf("mount %v unmount %v, want %v and %v", mounter.mountCalled, mounter.unmountCalled, tt.wantMount, tt.wantUnmount)
			}
		})
	}
}

// The mock Unmount claims success and changes nothing, as the real one did when a second mount lay
// under the one it took off. What is in the target must survive that.
func TestNodeUnpublishVolume_NeverDeletesContents(t *testing.T) {
	target := filepath.Join(t.TempDir(), "mount")
	file := filepath.Join(target, "repos", "data")
	if err := os.MkdirAll(filepath.Dir(file), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	ns := heldNodeServer(&mockMounter{}, &mockNVMEConnector{})
	req := &csi.NodeUnpublishVolumeRequest{VolumeId: heldVolumeID, TargetPath: target}

	if _, err := ns.NodeUnpublishVolume(context.Background(), req); status.Code(err) != codes.Internal {
		t.Errorf("err = %v, want Internal", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("unpublish deleted the volume's data: %v", err)
	}

	if err := os.RemoveAll(filepath.Join(target, "repos")); err != nil {
		t.Fatal(err)
	}
	if _, err := ns.NodeUnpublishVolume(context.Background(), req); err != nil {
		t.Errorf("empty target: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("target should be gone, stat: %v", err)
	}
}
