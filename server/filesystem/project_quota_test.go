package filesystem

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/internal/projectquota"
)

func TestProjectQuotaLifecycle(t *testing.T) {
	mount := os.Getenv("WINGS_TEST_EXT4_QUOTA_MOUNT")
	if mount == "" {
		t.Skip("requires a disposable ext4 quota mount and no CAP_SYS_RESOURCE")
	}

	cfg := &config.Configuration{AuthenticationToken: "test"}
	cfg.System.User.Uid = os.Getuid()
	cfg.System.User.Gid = os.Getgid()
	config.Set(cfg)

	root, err := os.MkdirTemp(mount, "lifecycle-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})

	const (
		first  = "5f360f3f-4068-43b8-86d2-57808f30303f"
		second = "2d22279d-ba2f-43db-9701-0d166ad2e4da"
		legacy = "d58ab6e4-b2b9-4d39-a481-490e5cff05cc"
		link   = "148ec80a-1264-4706-9c64-cbcf9460b217"
		mib    = 1024 * 1024
	)
	volumes, err := projectquota.OpenVolumes(root, 64)
	if err != nil {
		t.Fatal(err)
	}

	if other, err := projectquota.OpenVolumes(root, 64); err == nil {
		_ = other.Close()
		_ = volumes.Close()
		t.Fatal("two processes can open the same quota registry")
	}

	limited, err := NewWithProjectQuota(volumes, first, 2*mib, nil)
	if err != nil {
		_ = volumes.Close()
		t.Fatal(err)
	}
	neighbor, err := NewWithProjectQuota(volumes, second, 8*mib, nil)
	if err != nil {
		_ = volumes.Close()
		t.Fatal(err)
	}
	if err := volumes.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen as a restarted daemon. A persisted directory must load with
	// its original assignment and quota, even with data already present.
	assertLimitWrite(t, limited.Path(), "within-limit", 512*1024, nil)
	volumes, err = projectquota.OpenVolumes(root, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer volumes.Close()
	limited, err = NewWithProjectQuota(volumes, first, 2*mib, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := limited.SetDiskLimit(128 * 1024); err == nil || limited.MaxDisk() != 2*mib {
		t.Fatalf("disk limit reduced below used space, err=%v limit=%d", err, limited.MaxDisk())
	}
	assertLimitWrite(t, limited.Path(), "over-limit", 3*mib, unix.EDQUOT)
	assertLimitWrite(t, neighbor.Path(), "neighbor", 3*mib, nil)

	before, err := os.Stat(limited.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := limited.TruncateRootDirectory(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(limited.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("restore replaced the root inode carrying project inheritance")
	}
	files, err := os.ReadDir(limited.Path())
	if err != nil || len(files) != 0 {
		t.Fatalf("restore truncation left entries: %v, %v", files, err)
	}
	assertLimitWrite(t, limited.Path(), "restored-over-limit", 3*mib, unix.EDQUOT)
	if err := limited.SetDiskLimit(4 * mib); err != nil {
		t.Fatal(err)
	}
	if err := limited.TruncateRootDirectory(); err != nil {
		t.Fatal(err)
	}
	assertLimitWrite(t, limited.Path(), "restored-with-larger-limit", 3*mib, nil)

	if err := os.RemoveAll(limited.Path()); err != nil {
		t.Fatal(err)
	}
	if err := limited.EnsureDataDirectoryExists(); err != nil {
		t.Fatal(err)
	}
	assertLimitWrite(t, limited.Path(), "recreated-over-limit", 5*mib, unix.EDQUOT)

	legacyRoot := filepath.Join(root, legacy)
	if err := os.Mkdir(legacyRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(legacyRoot, "existing-world")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWithProjectQuota(volumes, legacy, 2*mib, nil); err == nil {
		t.Fatal("published an existing unassigned world")
	}
	if data, err := os.ReadFile(existing); err != nil || string(data) != "keep" {
		t.Fatalf("failed adoption changed the world: %v, %v", data, err)
	}
	if err := os.Symlink(neighbor.Path(), filepath.Join(root, link)); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWithProjectQuota(volumes, link, 2*mib, nil); err == nil {
		t.Fatal("accepted a symlink in place of a server directory")
	}
	if _, err := NewWithProjectQuota(volumes, link, 0, nil); err == nil {
		t.Fatal("accepted an unlimited project quota")
	}
}

func assertLimitWrite(t *testing.T, root, name string, bytes int, expected error) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(root, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	_, err = file.Write(make([]byte, bytes))
	if err == nil {
		err = file.Sync()
	}
	if !errors.Is(err, expected) {
		t.Fatalf("write %s: got %v, want %v", name, err, expected)
	}
}
