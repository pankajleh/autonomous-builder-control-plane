//go:build linux

package anchor

import (
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"
	"unsafe"
)

// MaxXattrBytes bounds one extended attribute read here; ABCP's own are at most 8 KiB.
const MaxXattrBytes = 64 << 10

// OpenNoFollow opens an existing directory or file read-only without following a final symlink.
func OpenNoFollow(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// ReadFile reads a regular file of at most limit bytes, never through a symlink.
func ReadFile(path string, limit int64) ([]byte, error) {
	file, err := OpenNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var stat syscall.Stat_t
	if err := syscall.Fstat(int(file.Fd()), &stat); err != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFREG || stat.Size > limit {
		return nil, Unexpected("%s is not a regular file of at most %d bytes", path, limit)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit || int64(len(data)) != stat.Size {
		return nil, Unexpected("%s could not be read whole", path)
	}
	return data, nil
}

// Xattr reads one extended attribute of the object at path, never through a symlink.
func Xattr(path, name string) ([]byte, bool, error) {
	file, err := OpenNoFollow(path)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	return FileXattr(int(file.Fd()), name)
}

// FileXattr reads one extended attribute of an open object.
func FileXattr(fd int, name string) ([]byte, bool, error) {
	pointer, err := syscall.BytePtrFromString(name)
	if err != nil {
		return nil, false, err
	}
	buffer := make([]byte, MaxXattrBytes+1)
	size, _, errno := syscall.Syscall6(syscall.SYS_FGETXATTR, uintptr(fd), uintptr(unsafe.Pointer(pointer)),
		uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)), 0, 0)
	if errno == syscall.ENODATA {
		return nil, false, nil
	}
	if errno != 0 {
		return nil, false, errno
	}
	if size > MaxXattrBytes {
		return nil, false, Unexpected("extended attribute %s is over %d bytes", name, MaxXattrBytes)
	}
	return append([]byte(nil), buffer[:int(size)]...), true, nil
}

// SetFileXattr sets one extended attribute of an open object, creating or replacing it.
func SetFileXattr(fd int, name string, data []byte) error {
	pointer, err := syscall.BytePtrFromString(name)
	if err != nil || len(data) == 0 {
		return Unexpected("extended attribute %s cannot be set", name)
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_FSETXATTR, uintptr(fd), uintptr(unsafe.Pointer(pointer)),
		uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// UserXattrs reads every user.* extended attribute of an open object.
func UserXattrs(fd int) (map[string][]byte, error) {
	buffer := make([]byte, MaxXattrBytes)
	size, _, errno := syscall.Syscall(syscall.SYS_FLISTXATTR, uintptr(fd), uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
	if errno != 0 {
		return nil, errno
	}
	names := strings.Split(string(buffer[:int(size)]), "\x00")
	sort.Strings(names)
	result := map[string][]byte{}
	for _, name := range names {
		if !strings.HasPrefix(name, "user.") {
			continue
		}
		value, found, err := FileXattr(fd, name)
		if err != nil {
			return nil, err
		}
		if found {
			result[name] = value
		}
	}
	return result, nil
}

// InProgress refuses an open of a service root, given its pinned descriptor, while a relocation's gate is up there, but
// in the process checking that relocation (AllowCheck).
func InProgress(rootFD int) error {
	directory, err := syscall.Openat(rootFD, StateDirectory, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return ErrInProgress
	}
	defer syscall.Close(directory)
	marker, err := syscall.Openat(directory, ApplyingName, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return nil
	}
	if err != nil {
		return ErrInProgress
	}
	defer syscall.Close(marker)
	token := allowedToken()
	if token == "" {
		return ErrInProgress
	}
	buffer := make([]byte, 129)
	count, err := syscall.Read(marker, buffer)
	if err != nil || count != len(token) || string(buffer[:count]) != token {
		return ErrInProgress
	}
	return nil
}
