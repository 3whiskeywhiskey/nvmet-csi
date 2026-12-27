package driver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"

	"gitea.whiskey.works/whiskey-works/nvmet-csi/pkg/circuitbreaker"
	"gitea.whiskey.works/whiskey-works/nvmet-csi/pkg/mount"
	"gitea.whiskey.works/whiskey-works/nvmet-csi/pkg/observability"
)

// TestRealMounts runs the node service against the kernel: an ext4 on a loop device, under a shared
// mount as kubelet's directory is. It mounts things as root, so
// it runs only when asked to: "make test-mounts" on a throwaway Linux machine, as CI does.
func TestRealMounts(t *testing.T) {
	if os.Getenv("NVMET_CSI_REAL_MOUNTS") == "" {
		t.Skip("run with make test-mounts")
	}
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	base := t.TempDir()
	run("mount", "-t", "tmpfs", "tmpfs", base)
	run("mount", "--make-shared", base)
	t.Cleanup(func() { _ = exec.Command("umount", "-R", "-l", base).Run() })
	image := filepath.Join(base, "disk.img")
	run("truncate", "-s", "64M", image)
	device := run("losetup", "--find", "--show", image)
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", device).Run() })

	staging := filepath.Join(base, "plugins/globalmount")
	target := filepath.Join(base, "pods/a/volumes/kubernetes.io~csi", heldVolumeID, "mount")
	other := filepath.Join(base, "pods/b/volumes/kubernetes.io~csi", heldVolumeID, "mount")
	ns := &NodeServer{
		driver:         &Driver{name: "nvmet.csi.whiskey.works", version: "test", metrics: observability.NewMetrics()},
		mounter:        mount.NewMounter(),
		nvmeConn:       &mockNVMEConnector{devicePath: device},
		nodeID:         "test-node",
		circuitBreaker: circuitbreaker.NewVolumeCircuitBreaker(),
	}
	ctx := context.Background()
	layers := func(path string) int {
		t.Helper()
		mounts, err := mount.GetMountsWithTimeout(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, m := range mounts {
			if m.Mountpoint == path {
				n++
			}
		}
		return n
	}
	stage := func() {
		t.Helper()
		if _, err := ns.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
			VolumeId: heldVolumeID, StagingTargetPath: staging, VolumeCapability: createFilesystemVolumeCapability(),
			VolumeContext: map[string]string{
				"nqn": "nqn.2000-02.com.mikrotik:" + heldVolumeID, "nvmeAddress": "198.51.100.20", "nvmePort": "4420",
			},
		}); err != nil {
			t.Fatalf("stage: %v", err)
		}
	}
	publish := func(path string) {
		t.Helper()
		if _, err := ns.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
			VolumeId: heldVolumeID, StagingTargetPath: staging, TargetPath: path, VolumeCapability: createFilesystemVolumeCapability(),
		}); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	unpublish := func(path string) {
		t.Helper()
		if _, err := ns.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: heldVolumeID, TargetPath: path}); err != nil {
			t.Errorf("unpublish: %v", err)
		}
	}

	stage()
	publish(target)
	data := filepath.Join(target, "repos", "data")
	if err := os.MkdirAll(filepath.Dir(data), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(data, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}

	// Kubelet restarts twice
	for i := 0; i < 2; i++ {
		stage()
		publish(target)
	}
	if s, p := layers(staging), layers(target); s != 1 || p != 1 {
		t.Errorf("after two kubelet restarts: staging has %d mounts, target %d; want 1 and 1", s, p)
	}

	// The stacks the driver used to leave behind: 1, 3, 7
	if layers(target) == 1 {
		// The driver mounted the device on the staging path again. Only the newer mount API can do
		// that; binding a private mount of the same device stacks the same way everywhere.
		private := t.TempDir()
		run("mount", device, private)
		run("mount", "--make-private", private)
		defer func() { _ = exec.Command("umount", private).Run() }()
		for i := 0; i < 2; i++ {
			if err := unix.Mount(private, staging, "", unix.MS_BIND, ""); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mount(staging, target, "", unix.MS_BIND, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if s, p := layers(staging), layers(target); s != 7 || p != 7 {
		t.Fatalf("staging has %d mounts, target %d; want the 7 and 7 seen in production", s, p)
	}

	// A second pod shares the volume while the first goes away
	publish(other)
	unpublish(target)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("target should be gone, stat: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(other, "repos", "data")); err != nil || string(got) != "keep" {
		t.Fatalf("the volume's data after unpublish: %q, %v", got, err)
	}

	unpublish(other)
	if err := ns.mounter.Unmount(staging); err != nil {
		t.Fatal(err)
	}
	if s := layers(staging); s != 0 {
		t.Errorf("staging still has %d mounts", s)
	}
	run("mount", device, staging)
	if got, err := os.ReadFile(filepath.Join(staging, "repos", "data")); err != nil || string(got) != "keep" {
		t.Fatalf("the volume's data after a fresh mount: %q, %v", got, err)
	}
}
