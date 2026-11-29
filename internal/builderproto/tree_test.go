package builderproto

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestATreeTravelsWithItsLinksAsLinks(t *testing.T) {
	root := filepath.Join(t.TempDir(), "files")
	os.MkdirAll(filepath.Join(root, "css"), 0o700)
	os.WriteFile(filepath.Join(root, "index.html"), []byte("<p>v1</p>\n"), 0o640)
	os.WriteFile(filepath.Join(root, "css", "site.css"), []byte("p{}\n"), 0o600)
	os.Symlink("../../../etc/passwd", filepath.Join(root, "outside"))
	os.Symlink("css/site.css", filepath.Join(root, "inside"))
	var stream bytes.Buffer
	entries, err := WriteTree(&stream, root)
	if err != nil || entries != 5 {
		t.Fatalf("WriteTree = %d, %v", entries, err)
	}
	dest := t.TempDir()
	if got, err := ExtractTree(bytes.NewReader(stream.Bytes()), dest); err != nil || got != 5 {
		t.Fatalf("ExtractTree = %d, %v", got, err)
	}
	if data, _ := os.ReadFile(filepath.Join(dest, "index.html")); string(data) != "<p>v1</p>\n" {
		t.Fatalf("index.html = %q", data)
	}
	if info, _ := os.Stat(filepath.Join(dest, "index.html")); info.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", info.Mode())
	}
	for name, target := range map[string]string{"outside": "../../../etc/passwd", "inside": "css/site.css"} {
		if got, err := os.Readlink(filepath.Join(dest, name)); err != nil || got != target {
			t.Fatalf("%s is not the link %q: %q %v", name, target, got, err)
		}
	}
}

func TestATreeWithAFIFOIsRefused(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Skip(err)
	}
	var stream bytes.Buffer
	if _, err := WriteTree(&stream, root); !errors.Is(err, ErrTreeEntry) {
		t.Fatalf("a FIFO: %v", err)
	}
}

func tarOf(t *testing.T, headers ...*tar.Header) []byte {
	t.Helper()
	var buffer bytes.Buffer
	out := tar.NewWriter(&buffer)
	for _, header := range headers {
		if err := out.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if header.Size > 0 {
			out.Write(bytes.Repeat([]byte("x"), int(header.Size)))
		}
	}
	out.Close()
	return buffer.Bytes()
}

func TestAStreamThatLeavesItsTreeOrCarriesADeviceIsRefused(t *testing.T) {
	cases := map[string][]byte{
		"a device":            tarOf(t, &tar.Header{Name: "null", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3, Mode: 0o600}),
		"a FIFO":              tarOf(t, &tar.Header{Name: "pipe", Typeflag: tar.TypeFifo, Mode: 0o600}),
		"a hard link":         tarOf(t, &tar.Header{Name: "a", Typeflag: tar.TypeReg, Mode: 0o600}, &tar.Header{Name: "b", Typeflag: tar.TypeLink, Linkname: "a"}),
		"a parent name":       tarOf(t, &tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}),
		"an absolute name":    tarOf(t, &tar.Header{Name: "/etc/escape", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}),
		"a name through link": tarOf(t, &tar.Header{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "/etc"}, &tar.Header{Name: "l/escape", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}),
		"an unclean name":     tarOf(t, &tar.Header{Name: "a/./b", Typeflag: tar.TypeReg, Mode: 0o600}),
	}
	for name, stream := range cases {
		dest := t.TempDir()
		if _, err := ExtractTree(bytes.NewReader(stream), dest); err == nil {
			t.Errorf("%s was extracted", name)
		}
	}
	if _, err := os.Stat("/etc/escape"); err == nil {
		t.Fatal("a stream wrote outside its tree")
	}
	dest := t.TempDir()
	setID := tarOf(t, &tar.Header{Name: "tool", Typeflag: tar.TypeReg, Mode: 0o4755, Size: 2})
	if _, err := ExtractTree(bytes.NewReader(setID), dest); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(filepath.Join(dest, "tool")); info.Mode()&os.ModeSetuid != 0 {
		t.Fatal("a set-ID bit came through")
	}
}
