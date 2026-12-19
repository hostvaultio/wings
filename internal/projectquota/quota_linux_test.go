package projectquota

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestKernelRecordSizes(t *testing.T) {
	if unsafe.Sizeof(fsxattr{}) != 28 || unsafe.Sizeof(quotaRecord{}) != 72 || unsafe.Sizeof(quotaState{}) != 160 {
		t.Fatal("project quota syscall structs do not match the Linux ABI")
	}
}

func TestApplyRejectsInvalidLimits(t *testing.T) {
	for _, input := range []struct {
		project uint32
		bytes   uint64
		inodes  uint64
	}{
		{0, 1024, 1},
		{1, 0, 1},
		{1, 1023, 1},
		{1, 1024, 0},
	} {
		if err := Apply(nil, input.project, input.bytes, input.inodes); err == nil {
			t.Errorf("accepted invalid limits: %+v", input)
		}
	}
}

func TestRejectsNonDirectory(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "file")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := Apply(file, 1, 1024, 1); err == nil || !strings.Contains(err.Error(), "requires a directory") {
		t.Fatalf("expected directory error, got %v", err)
	}
}

// Run as root on a fresh ext4 image with project quotas enabled. The child
// writer runs without CAP_SYS_RESOURCE so it is subject to the filesystem limits.
func TestExt4EnforcesProjectQuotas(t *testing.T) {
	mount := os.Getenv("WINGS_TEST_EXT4_QUOTA_MOUNT")
	if mount == "" {
		t.Skip("requires a disposable ext4 quota mount")
	}

	root, err := os.MkdirTemp(mount, "project-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	dirs := make([]*os.File, 0, 3)
	for _, name := range []string{"limited", "neighbor", "unassigned"} {
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		dir, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		dirs = append(dirs, dir)
	}

	const mib = 1024 * 1024
	if err := Apply(dirs[0], 1001, 2*mib, 8); err != nil {
		t.Fatal(err)
	}
	if err := Apply(dirs[1], 1002, 16*mib, 16); err != nil {
		t.Fatal(err)
	}
	if err := Apply(dirs[0], 1002, 2*mib, 8); err == nil {
		t.Fatal("reassigned an existing project")
	}
	if err := os.WriteFile(filepath.Join(dirs[2].Name(), "existing"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Apply(dirs[2], 1003, 2*mib, 8); err == nil {
		t.Fatal("assigned a project over previously uncharged data")
	}

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("setpriv", "--bounding-set=-sys_resource", binary, "-test.run=^TestQuotaChildWriter$", "-test.v")
	child.Env = append(os.Environ(), "WINGS_TEST_QUOTA_WRITER_PATH="+root)
	if result, err := child.CombinedOutput(); err != nil {
		t.Fatalf("quota-limited writer: %v\n%s", err, result)
	}

	if err := Apply(dirs[0], 1001, 2*mib, 8); err != nil {
		t.Fatalf("reapplying the same limits: %v", err)
	}
	if err := Apply(dirs[1], 1002, mib, 16); err == nil {
		t.Fatal("accepted a hard limit below existing usage")
	}
}

func TestQuotaChildWriter(t *testing.T) {
	root := os.Getenv("WINGS_TEST_QUOTA_WRITER_PATH")
	if root == "" {
		t.Skip("started by the ext4 quota test")
	}

	write := func(name string) error {
		file, err := os.OpenFile(filepath.Join(root, name, "data"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer file.Close()
		if _, err := file.Write(make([]byte, 4*1024*1024)); err != nil {
			return err
		}
		return file.Sync()
	}
	if err := write("limited"); !errors.Is(err, unix.EDQUOT) {
		t.Fatalf("expected block quota enforcement, got %v", err)
	}
	if err := write("neighbor"); err != nil {
		t.Fatalf("neighboring project write failed: %v", err)
	}
	for i := 0; i < 8; i++ {
		path := filepath.Join(root, "limited", fmt.Sprintf("inode-%d", i))
		err := os.WriteFile(path, nil, 0o600)
		if errors.Is(err, unix.EDQUOT) && i > 0 {
			return
		}
		if err != nil {
			t.Fatalf("unexpected error creating inode %d: %v", i, err)
		}
	}
	t.Fatal("inode quota allowed too many files")
}
