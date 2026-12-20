// Package projectquota configures Linux filesystem project quotas.
package projectquota

import (
	"errors"
	"fmt"
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	extFilesystemMagic = 0xef53

	// Linux uapi/linux/fs.h, quota.h and dqblk_xfs.h. The ioctl encodings
	// below use the generic ABI shared by the Wings amd64 and arm64 builds.
	getFSXAttr     = 0x801c581f
	setFSXAttr     = 0x401c5820
	projectInherit = 0x00000200

	projectQuotaType   = 2
	getQuota           = 0x800007
	setQuota           = 0x800008
	getQuotaState      = 0x5808
	projectEnforcement = 1 << 5
	blockLimits        = 1 << 0
	inodeLimits        = 1 << 2
	quotaBlockBytes    = 1024
)

type fsxattr struct {
	flags, extSize, nextents, project, cowExtSize uint32
	_                                             [8]byte
}

type quotaRecord struct {
	blockHard, blockSoft, usedBytes  uint64
	inodeHard, inodeSoft, usedInodes uint64
	blockTime, inodeTime             uint64
	valid                            uint32
	_                                uint32
}

type quotaState struct {
	version uint8
	_       uint8
	flags   uint16
	_       [156]byte
}

// Apply sets and verifies a project's hard byte and inode limits, then marks an
// empty directory to inherit that project. A retry on the same project is safe;
// a differently assigned directory and a nonempty unassigned directory are
// rejected. The caller must reserve a unique nonzero project ID on this
// filesystem and hold the lifecycle lock before exposing the directory to writers.
// The caller retains ownership of dir and must open it as a readable directory.
func Apply(dir *os.File, project uint32, hardBytes, hardInodes uint64) error {
	if project == 0 || hardBytes == 0 || hardBytes%quotaBlockBytes != 0 || hardInodes == 0 {
		return errors.New("project ID and inode limit must be positive, and byte limit a positive multiple of 1024")
	}

	conn, err := dir.SyscallConn()
	if err != nil {
		return fmt.Errorf("open directory descriptor: %w", err)
	}

	var applyErr error
	if err := conn.Control(func(fd uintptr) {
		applyErr = apply(fd, project, hardBytes, hardInodes)
	}); err != nil {
		return fmt.Errorf("use directory descriptor: %w", err)
	}
	return applyErr
}

func apply(fd uintptr, project uint32, hardBytes, hardInodes uint64) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(fd), &st); err != nil {
		return fmt.Errorf("stat quota directory: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("project quota requires a directory")
	}

	if err := verifyEnforcement(fd); err != nil {
		return err
	}

	var attr fsxattr
	if err := ioctl(fd, getFSXAttr, &attr); err != nil {
		return fmt.Errorf("read directory project: %w", err)
	}
	switch {
	case attr.project == project && attr.flags&projectInherit != 0:
		return applyLimits(fd, project, hardBytes, hardInodes)
	case attr.project != 0:
		return fmt.Errorf("directory has an unexpected project assignment (ID %d, inheritance %t)", attr.project, attr.flags&projectInherit != 0)
	}

	if err := requireEmpty(fd); err != nil {
		return err
	}
	if err := applyLimits(fd, project, hardBytes, hardInodes); err != nil {
		return err
	}

	attr.project = project
	attr.flags |= projectInherit
	if err := ioctl(fd, setFSXAttr, &attr); err != nil {
		return fmt.Errorf("assign directory project: %w", err)
	}
	if err := ioctl(fd, getFSXAttr, &attr); err != nil {
		return fmt.Errorf("verify directory project: %w", err)
	}
	if attr.project != project || attr.flags&projectInherit == 0 {
		return errors.New("directory project assignment did not persist")
	}
	return nil
}

func verifyEnforcement(fd uintptr) error {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(fd), &fs); err != nil {
		return fmt.Errorf("stat quota filesystem: %w", err)
	}
	if fs.Type != extFilesystemMagic {
		return errors.New("project quota requires an ext4 filesystem")
	}
	state := quotaState{version: 1}
	if err := quotactl(fd, getQuotaState, 0, unsafe.Pointer(&state)); err != nil {
		return fmt.Errorf("read filesystem quota state: %w", err)
	}
	if state.flags&projectEnforcement == 0 {
		return errors.New("project quota enforcement is disabled on this filesystem")
	}

	return nil
}

func requireEmpty(fd uintptr) error {
	// Open a separate directory stream without resolving the original path.
	checkFD, err := unix.Openat(int(fd), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open quota directory for inspection: %w", err)
	}
	dir := os.NewFile(uintptr(checkFD), "quota directory")
	defer dir.Close()
	entries, err := dir.Readdirnames(1)
	if len(entries) != 0 {
		return errors.New("cannot assign a project quota to a nonempty unassigned directory")
	}
	if err != io.EOF {
		return fmt.Errorf("inspect quota directory: %w", err)
	}
	return nil
}

func applyLimits(fd uintptr, project uint32, hardBytes, hardInodes uint64) error {
	var current quotaRecord
	if err := quotactl(fd, getQuota, project, unsafe.Pointer(&current)); err != nil {
		return fmt.Errorf("read project limits and usage: %w", err)
	}
	if current.usedBytes > hardBytes || current.usedInodes > hardInodes {
		return errors.New("project usage exceeds the requested hard limits")
	}

	hardBlocks := hardBytes / quotaBlockBytes
	if current.blockHard == hardBlocks && current.inodeHard == hardInodes &&
		current.blockSoft == 0 && current.inodeSoft == 0 {
		return nil
	}
	limits := quotaRecord{blockHard: hardBlocks, inodeHard: hardInodes, valid: blockLimits | inodeLimits}
	if err := quotactl(fd, setQuota, project, unsafe.Pointer(&limits)); err != nil {
		return fmt.Errorf("set project limits: %w", err)
	}
	if err := quotactl(fd, getQuota, project, unsafe.Pointer(&current)); err != nil {
		return fmt.Errorf("verify project limits: %w", err)
	}
	if current.blockHard != hardBlocks || current.inodeHard != hardInodes ||
		current.blockSoft != 0 || current.inodeSoft != 0 {
		return errors.New("requested project limits did not persist")
	}
	return nil
}

func quotactl(fd uintptr, cmd uint32, project uint32, data unsafe.Pointer) error {
	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL_FD, fd, uintptr(cmd<<8|projectQuotaType),
		uintptr(project), uintptr(data), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func ioctl(fd uintptr, request uintptr, attr *fsxattr) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, request, uintptr(unsafe.Pointer(attr)))
	if errno != 0 {
		return errno
	}
	return nil
}
