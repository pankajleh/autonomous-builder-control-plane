//go:build linux

package builder

import (
	"errors"
	"os"
	"syscall"
)

// The build writes its repository and its session folder, so abcp builder reads them only through folders it opened
// without following a link: a link the build put there leads nowhere, never to the credential, another run's folder or
// the staging.

const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

// openFolderBeneath opens root (a folder abcp builder made) and then each of parts in turn, none through a link.
func openFolderBeneath(root string, parts ...string) (*os.File, error) {
	fd, err := syscall.Open(root, dirFlags, 0)
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		next, err := syscall.Openat(fd, part, dirFlags, 0)
		_ = syscall.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), root), nil
}

// openFolderAt opens the folder name in dir, not through a link.
func openFolderAt(dir *os.File, name string) (*os.File, error) {
	fd, err := syscall.Openat(int(dir.Fd()), name, dirFlags, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// openRegularAt opens the regular file name in dir for reading, not through a link, with one link only (a hard link
// would be another file's), and answers its size.
func openRegularAt(dir *os.File, name string) (*os.File, int64, error) {
	fd, err := syscall.Openat(int(dir.Fd()), name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, 0, err
	}
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFREG || stat.Nlink != 1 {
		_ = syscall.Close(fd)
		return nil, 0, errors.New("not a regular file of one link")
	}
	return os.NewFile(uintptr(fd), name), stat.Size, nil
}
