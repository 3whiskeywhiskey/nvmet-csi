package mount

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/sys/mountinfo"
)

// fakeStack is a mount table with a number of mounts stacked at one path. umount takes one off.
type fakeStack struct {
	target  string
	layers  int
	listErr error
	busy    bool // plain umount fails, umount -l works
	stuck   bool // umount succeeds without removing anything
	umounts int
}

func (f *fakeStack) list(context.Context) ([]*mountinfo.Info, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	mounts := []*mountinfo.Info{{ID: 1, Mountpoint: "/"}}
	for i := 0; i < f.layers; i++ {
		mounts = append(mounts, &mountinfo.Info{ID: i + 2, Parent: i + 1, Mountpoint: f.target})
	}
	return mounts, nil
}

func (f *fakeStack) mounter() *mounter {
	return &mounter{
		listMounts: f.list,
		execCommand: func(name string, args ...string) *exec.Cmd {
			if name != "umount" {
				return exec.Command("false")
			}
			f.umounts++
			if f.busy && args[0] != "-l" {
				return exec.Command("false")
			}
			if !f.stuck {
				f.layers--
			}
			return exec.Command("true")
		},
	}
}

func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestUnmount(t *testing.T) {
	tests := []struct {
		name        string
		stack       fakeStack
		wantUmounts int
		wantLayers  int
		wantErr     string
	}{
		{name: "not mounted"},
		{name: "one mount", stack: fakeStack{layers: 1}, wantUmounts: 1},
		{name: "seven stacked mounts", stack: fakeStack{layers: 7}, wantUmounts: 7},
		{name: "busy", stack: fakeStack{layers: 2, busy: true}, wantUmounts: 1, wantLayers: 2, wantErr: "umount failed"},
		{name: "umount changes nothing", stack: fakeStack{layers: 2, stuck: true}, wantUmounts: 1, wantLayers: 2, wantErr: "remain"},
		{name: "mount table unreadable", stack: fakeStack{layers: 1, listErr: errors.New("timed out")}, wantLayers: 1, wantErr: "timed out"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.stack
			f.target = resolvedTempDir(t)
			err := f.mounter().Unmount(f.target)
			if tt.wantErr == "" && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("err = %v, want one containing %q", err, tt.wantErr)
			}
			if f.umounts != tt.wantUmounts || f.layers != tt.wantLayers {
				t.Errorf("%d umounts leaving %d layers, want %d leaving %d", f.umounts, f.layers, tt.wantUmounts, tt.wantLayers)
			}
		})
	}
}

func TestIsLikelyMountPoint(t *testing.T) {
	dir := resolvedTempDir(t)
	tests := []struct {
		name    string
		path    string
		stack   fakeStack
		want    bool
		wantErr bool
	}{
		{name: "mounted", path: dir, stack: fakeStack{target: dir, layers: 1}, want: true},
		{name: "stacked", path: dir, stack: fakeStack{target: dir, layers: 3}, want: true},
		{name: "not mounted", path: dir},
		{name: "missing path", path: "/nonexistent-path-for-testing/mount"},
		{name: "unreadable table is an error", path: dir, stack: fakeStack{listErr: errors.New("boom")}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.stack.mounter().IsLikelyMountPoint(tt.path)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("got %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestForceUnmount(t *testing.T) {
	tests := []struct {
		name       string
		stack      fakeStack
		wantLayers int
		wantErr    bool
	}{
		{name: "not mounted"},
		{name: "normal unmount", stack: fakeStack{layers: 3}},
		{name: "busy, every layer unmounted lazily", stack: fakeStack{layers: 3, busy: true}},
		{name: "unreadable table is not success", stack: fakeStack{layers: 1, listErr: errors.New("boom")}, wantLayers: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.stack
			f.target = resolvedTempDir(t)
			err := f.mounter().ForceUnmount(f.target, 100*time.Millisecond)
			if (err != nil) != tt.wantErr || f.layers != tt.wantLayers {
				t.Errorf("err %v leaving %d layers; want error %v leaving %d", err, f.layers, tt.wantErr, tt.wantLayers)
			}
		})
	}
}
