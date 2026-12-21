package projectquota

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const registryName = ".wings-project-quotas.sqlite"

// Volumes owns quota assignments for one Wings data directory. Assignments
// survive daemon and host restarts, and deleting a server never frees its ID
// for another server. Keep the registry with the filesystem it describes.
type Volumes struct {
	mu         sync.Mutex
	root       *os.File
	db         *sql.DB
	inodeLimit uint64
}

// OpenVolumes opens the registry and exclusively locks the data directory for
// this daemon. The data directory must be on a project-quota-enabled ext4
// filesystem and writable only by its root owner.
func OpenVolumes(path string, inodeLimit uint64) (*Volumes, error) {
	if inodeLimit == 0 {
		return nil, errors.New("project quota requires a positive inode limit")
	}
	if err := checkWriterCapabilities(); err != nil {
		return nil, err
	}

	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open project quota data directory: %w", err)
	}
	v := &Volumes{root: os.NewFile(uintptr(fd), path), inodeLimit: inodeLimit}
	if err := v.initialize(fd); err != nil {
		_ = v.Close()
		return nil, err
	}
	return v, nil
}

func checkWriterCapabilities() error {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&header, &data[0]); err != nil {
		return fmt.Errorf("read Wings process capabilities: %w", err)
	}
	bounding, err := unix.PrctlRetInt(unix.PR_CAPBSET_READ, unix.CAP_SYS_RESOURCE, 0, 0, 0)
	if err != nil {
		return fmt.Errorf("read Wings capability bounding set: %w", err)
	}
	if bounding != 0 || (data[0].Effective|data[0].Permitted|data[0].Inheritable)&(1<<unix.CAP_SYS_RESOURCE) != 0 {
		return errors.New("project quotas require Wings to run without CAP_SYS_RESOURCE")
	}
	if data[0].Effective&(1<<unix.CAP_SYS_ADMIN) == 0 {
		return errors.New("configuring project quotas requires CAP_SYS_ADMIN")
	}
	return nil
}

func (v *Volumes) initialize(fd int) error {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return err
	}
	if info.Uid != 0 || info.Mode&0o022 != 0 {
		return errors.New("project quota data directory must be root-owned and must not be writable by group or others")
	}
	if err := verifyEnforcement(uintptr(fd)); err != nil {
		return err
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock Wings project quota data directory: %w", err)
	}

	// Refuse symlinks, mounted files, and existing registries that others can
	// modify. SQLite reopens the file by path under the protected directory.
	registryFD, err := openAt(fd, registryName, unix.O_CREAT|unix.O_RDWR|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return fmt.Errorf("open project quota registry: %w", err)
	}
	defer unix.Close(registryFD)
	if err := unix.Fstat(registryFD, &info); err != nil {
		return err
	}
	if info.Uid != 0 || info.Mode&unix.S_IFMT != unix.S_IFREG || info.Mode&0o077 != 0 || info.Nlink != 1 {
		return errors.New("project quota registry must be a private root-owned regular file")
	}

	path := filepath.Join(v.root.Name(), registryName)
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=synchronous%28FULL%29"}
	registry, err := gorm.Open(sqlite.Open(dsn.String()), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return fmt.Errorf("connect to project quota registry: %w", err)
	}
	v.db, err = registry.DB()
	if err != nil {
		return err
	}
	v.db.SetMaxOpenConns(1)
	_, err = v.db.Exec(`CREATE TABLE IF NOT EXISTS projects (
		server_uuid TEXT PRIMARY KEY NOT NULL,
		project_id INTEGER NOT NULL UNIQUE CHECK (project_id > 0 AND project_id < 4294967295)
	)`)
	if err != nil {
		return fmt.Errorf("initialize project quota registry: %w", err)
	}
	return v.root.Sync()
}

// Close releases the registry and node-local lock.
func (v *Volumes) Close() error {
	var err error
	if v.db != nil {
		err = v.db.Close()
	}
	return errors.Join(err, v.root.Close())
}

// Prepare creates or verifies a server directory and returns its open directory descriptor only
// after the kernel verifies its project quotas. Existing data without a
// verified assignment requires attended adoption. The caller closes the descriptor.
func (v *Volumes) Prepare(serverID string, hardBytes int64) (*os.File, error) {
	id, err := uuid.Parse(serverID)
	if err != nil || id == uuid.Nil || id.String() != serverID {
		return nil, errors.New("expected a canonical server UUID for project quota")
	}
	if hardBytes <= 0 || hardBytes%quotaBlockBytes != 0 {
		return nil, errors.New("project quota requires a finite positive disk limit in whole KiB")
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	rootFD := int(v.root.Fd())
	fd, err := openAt(rootFD, serverID, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if errors.Is(err, unix.ENOENT) {
		if err := unix.Mkdirat(rootFD, serverID, 0o755); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, fmt.Errorf("create project quota directory: %w", err)
		}
		fd, err = openAt(rootFD, serverID, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	}
	if err != nil {
		return nil, fmt.Errorf("open project quota directory: %w", err)
	}
	path := filepath.Join(v.root.Name(), serverID)
	dir := os.NewFile(uintptr(fd), path)

	project, err := v.projectID(serverID, uintptr(fd))
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	if err := Apply(dir, project, uint64(hardBytes), v.inodeLimit); err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("prepare project %d for server %s: %w", project, serverID, err)
	}
	if err := dir.Sync(); err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("persist project quota directory: %w", err)
	}
	return dir, nil
}

func (v *Volumes) projectID(serverID string, fd uintptr) (uint32, error) {
	var project uint32
	err := v.db.QueryRow("SELECT project_id FROM projects WHERE server_uuid = ?", serverID).Scan(&project)
	if !errors.Is(err, sql.ErrNoRows) {
		return project, err
	}

	var attr fsxattr
	if err := ioctl(fd, getFSXAttr, &attr); err != nil {
		return 0, fmt.Errorf("read project for unregistered directory: %w", err)
	}
	if attr.project != 0 {
		return 0, errors.New("directory has a project ID without a Wings registry assignment")
	}
	if err := requireEmpty(fd); err != nil {
		return 0, err
	}

	var next uint64
	if err := v.db.QueryRow("SELECT COALESCE(MAX(project_id), 0) + 1 FROM projects").Scan(&next); err != nil {
		return 0, fmt.Errorf("allocate project ID: %w", err)
	}
	if next >= math.MaxUint32 {
		return 0, errors.New("project ID registry exhausted")
	}

	// An existing allocation on this filesystem may belong to an external
	// writer or a registry that was lost. Do not overwrite its limits.
	var current quotaRecord
	project = uint32(next)
	if err := quotactl(fd, getQuota, project, unsafe.Pointer(&current)); err != nil {
		return 0, fmt.Errorf("verify new project ID is unused: %w", err)
	}
	if current.blockHard != 0 || current.blockSoft != 0 || current.inodeHard != 0 ||
		current.inodeSoft != 0 || current.usedBytes != 0 || current.usedInodes != 0 {
		return 0, fmt.Errorf("project ID %d already exists on the filesystem without a Wings registry assignment", project)
	}

	// Commit before touching the kernel. A crash after committing the ID can
	// retry using the same assignment, even if quota preparation was partial.
	if _, err := v.db.Exec("INSERT INTO projects (server_uuid, project_id) VALUES (?, ?)", serverID, project); err != nil {
		return 0, fmt.Errorf("reserve project ID: %w", err)
	}
	return project, nil
}

func openAt(parent int, name string, flags int, mode uint64) (int, error) {
	return unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Mode:    mode,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
}
