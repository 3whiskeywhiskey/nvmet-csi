package driver

import (
	"context"
	"fmt"

	"github.com/moby/sys/mountinfo"
	"k8s.io/klog/v2"

	"gitea.whiskey.works/whiskey-works/nvmet-csi/pkg/mount"
)

// Kubelet repeats NodeStageVolume and NodePublishVolume for the volumes of running pods whenever it
// restarts, and the CSI spec asks both to be idempotent. Mounting again puts another layer on top of
// the first. The staging path and its publish paths are also peers in one propagation group, so
// every layer appears on both, and the stack grows 1, 3, 7, 15 with each restart. These helpers let
// both calls see that their work is done.

// topMount returns the mount visible at path (the uppermost of a stack), or nil if there is none.
func topMount(mounts []*mountinfo.Info, path string) (*mountinfo.Info, error) {
	path, err := mount.ResolveMountPath(path)
	if err != nil {
		return nil, err
	}
	covered := map[int]bool{}
	for _, m := range mounts {
		if m.Mountpoint == path {
			covered[m.Parent] = true
		}
	}
	for _, m := range mounts {
		if m.Mountpoint == path && !covered[m.ID] {
			return m, nil
		}
	}
	return nil, nil
}

// clearOtherMount unmounts path if what is mounted there is not the wanted filesystem, and reports
// whether the wanted one is already in place.
func (ns *NodeServer) clearOtherMount(path string, current *mountinfo.Info, major, minor int) (bool, error) {
	if current.Major == major && current.Minor == minor && current.Root == "/" {
		return true, nil
	}
	klog.Warningf("%s has %d:%d (root %s) mounted instead of %d:%d, unmounting it",
		path, current.Major, current.Minor, current.Root, major, minor)
	if err := ns.mounter.Unmount(path); err != nil {
		return false, fmt.Errorf("unmount the old filesystem at %s: %w", path, err)
	}
	return false, nil
}

// alreadyStaged reports whether devicePath's filesystem is mounted at stagingPath. A different
// filesystem there (a device from before a reconnect) is unmounted.
func (ns *NodeServer) alreadyStaged(ctx context.Context, devicePath, stagingPath string) (bool, error) {
	mounts, err := listMounts(ctx)
	if err != nil {
		return false, err
	}
	current, err := topMount(mounts, stagingPath)
	if err != nil || current == nil {
		return false, err
	}
	major, minor, err := deviceNumber(devicePath)
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", devicePath, err)
	}
	return ns.clearOtherMount(stagingPath, current, major, minor)
}

// alreadyPublished reports whether the filesystem at stagingPath is also mounted at targetPath. A
// different filesystem there is unmounted.
func (ns *NodeServer) alreadyPublished(ctx context.Context, stagingPath, targetPath string) (bool, error) {
	mounts, err := listMounts(ctx)
	if err != nil {
		return false, err
	}
	current, err := topMount(mounts, targetPath)
	if err != nil || current == nil {
		return false, err
	}
	staged, err := topMount(mounts, stagingPath)
	if err != nil {
		return false, err
	}
	if staged == nil {
		return false, fmt.Errorf("staging path %s is not in the mount table", stagingPath)
	}
	return ns.clearOtherMount(targetPath, current, staged.Major, staged.Minor)
}
