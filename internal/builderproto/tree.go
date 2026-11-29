package builderproto

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// MaxTreeEntries bounds one read path's entries (§3.8).
const MaxTreeEntries = 20_000

// ErrTreeEntry says a read path holds what a dispatch never carries: a device, a FIFO, a socket, a name that leaves
// the tree, or more than MaxTreeEntries entries.
var ErrTreeEntry = errors.New("read path entry refused")

// WriteTree writes the folder at root as a tar stream: folders, regular files and symbolic links (the link's text,
// never followed). Any other kind of file is refused. Modes keep their permission bits, never set-ID ones.
func WriteTree(w io.Writer, root string) (int, error) {
	out := tar.NewWriter(w)
	entries := 0
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == root {
			return nil
		}
		entries++
		if entries > MaxTreeEntries {
			return fmt.Errorf("%w: more than %d entries", ErrTreeEntry, MaxTreeEntries)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		header := &tar.Header{Name: filepath.ToSlash(rel), Mode: int64(info.Mode().Perm()), Format: tar.FormatPAX}
		switch {
		case info.IsDir():
			header.Typeflag, header.Name = tar.TypeDir, header.Name+"/"
		case info.Mode().IsRegular():
			header.Typeflag, header.Size = tar.TypeReg, info.Size()
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(name)
			if err != nil {
				return err
			}
			header.Typeflag, header.Linkname = tar.TypeSymlink, target
		default:
			return fmt.Errorf("%w: %s is neither a folder, a regular file nor a link", ErrTreeEntry, rel)
		}
		if err := out.WriteHeader(header); err != nil {
			return err
		}
		if header.Typeflag == tar.TypeReg {
			file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			copied, err := io.Copy(out, io.LimitReader(file, header.Size))
			file.Close()
			if err != nil {
				return err
			}
			if copied != header.Size {
				return fmt.Errorf("%s changed while it was read", rel)
			}
		}
		return nil
	})
	if err != nil {
		return entries, err
	}
	return entries, out.Close()
}

// ExtractTree makes the tar stream's tree in dest, a folder that must be empty: every name inside dest, never through
// a link the stream made, files made new (no link followed), no set-ID bit, at most MaxTreeEntries entries.
func ExtractTree(r io.Reader, dest string) (int, error) {
	in := tar.NewReader(r)
	links := map[string]bool{}
	entries := 0
	for {
		header, err := in.Next()
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return entries, fmt.Errorf("%w: %v", ErrTreeEntry, err)
		}
		entries++
		if entries > MaxTreeEntries {
			return entries, fmt.Errorf("%w: more than %d entries", ErrTreeEntry, MaxTreeEntries)
		}
		name := strings.TrimSuffix(header.Name, "/")
		clean := path.Clean(name)
		if name == "" || clean != name || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsRune(clean, 0) {
			return entries, fmt.Errorf("%w: the name %q leaves the tree", ErrTreeEntry, header.Name)
		}
		for parent := path.Dir(clean); parent != "."; parent = path.Dir(parent) {
			if links[parent] {
				return entries, fmt.Errorf("%w: %q is inside a link", ErrTreeEntry, header.Name)
			}
		}
		target := filepath.Join(dest, filepath.FromSlash(clean))
		mode := os.FileMode(header.Mode).Perm()
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.Mkdir(target, 0o700); err != nil {
				return entries, err
			}
			if err := os.Chmod(target, mode|0o700); err != nil {
				return entries, err
			}
		case tar.TypeReg:
			file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
			if err != nil {
				return entries, err
			}
			_, copyErr := io.Copy(file, in)
			if err := errors.Join(copyErr, file.Chmod(mode), file.Close()); err != nil {
				return entries, err
			}
		case tar.TypeSymlink:
			if err := os.Symlink(header.Linkname, target); err != nil {
				return entries, err
			}
			links[clean] = true
		default:
			return entries, fmt.Errorf("%w: %q is neither a folder, a regular file nor a link", ErrTreeEntry, header.Name)
		}
	}
}
