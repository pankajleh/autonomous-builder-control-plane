// Package anchor is what moving a service root to another disk needs from the packages that keep identity anchors:
// records of a directory's or file's device and inode, checked whenever ABCP opens what they protect
// (docs/plans/relocate-service-root.md). Each owning package reads its own anchors, checks them against the objects they
// name and encodes them again for the objects' new identities; this package carries the identities, the changes and the
// gate that keeps ABCP out of a root while its anchors are being swapped.
package anchor

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"
)

// Identity is one object's device and inode.
type Identity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

func (i Identity) String() string { return fmt.Sprintf("%d:%d", i.Device, i.Inode) }

// Translator answers, for an object named by its absolute path, the identity it had where the anchors were written and
// the one it has once the relocation is in place. For a file the relocation rewrites, New is the identity of the staged
// file that takes its place, and Open opens that staged file.
type Translator interface {
	Old(path string) (Identity, error)
	New(path string) (Identity, error)
	Open(path string) (*os.File, error)
}

var (
	// ErrUnexpected is an anchor that does not decode, does not check, or names an object other than the one at its path.
	ErrUnexpected = errors.New("service root anchor does not check")
	// ErrInProgress refuses an open while a relocation's anchors are being swapped.
	ErrInProgress = errors.New("a relocation of this service root is in progress: run abcp relocate again to finish it")
)

// Unexpected wraps ErrUnexpected with where and why.
func Unexpected(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUnexpected, fmt.Sprintf(format, args...))
}

// Translate checks that recorded is the identity the object at path had, and answers its new identity.
func Translate(t Translator, path string, recorded Identity) (Identity, error) {
	if t == nil {
		return Identity{}, Unexpected("no translator")
	}
	old, err := t.Old(path)
	if err != nil {
		return Identity{}, err
	}
	if old != recorded {
		return Identity{}, Unexpected("%s is recorded as %s but the object there was %s", path, recorded, old)
	}
	return t.New(path)
}

// Change is one anchor's bytes before and after: a file's whole content, or one extended attribute of a directory or
// file when Xattr is set. A file's old bytes are kept only as their SHA-256; a large file (an activity log) keeps no
// new bytes either, and Produce computes them when they are written, so a plan's memory stays bounded.
type Change struct {
	Kind      string
	Path      string
	Xattr     string
	Old       []byte // an attribute's old value; nil for a file
	OldSHA256 string
	New       []byte
	Produce   func() ([]byte, error)
}

// Content answers the change's new bytes.
func (c Change) Content() ([]byte, error) {
	if c.Produce != nil {
		return c.Produce()
	}
	return c.New, nil
}

// Head is a hash chain's or journal's head before and after.
type Head struct {
	Name string `json:"name"`
	Old  string `json:"old"`
	New  string `json:"new"`
}

// Plan is every change and head one owner of anchors answers.
type Plan struct {
	Changes []Change
	Heads   []Head
}

func (p *Plan) Add(other Plan) {
	p.Changes = append(p.Changes, other.Changes...)
	p.Heads = append(p.Heads, other.Heads...)
}

// SHA256 is the hex SHA-256 of data.
func SHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (p *Plan) File(kind, path string, old, next []byte) {
	p.Changes = append(p.Changes, Change{Kind: kind, Path: path, OldSHA256: SHA256(old), New: next})
}

// LargeFile is a file whose new bytes produce computes when they are written.
func (p *Plan) LargeFile(kind, path, oldSHA256 string, produce func() ([]byte, error)) {
	p.Changes = append(p.Changes, Change{Kind: kind, Path: path, OldSHA256: oldSHA256, Produce: produce})
}

func (p *Plan) Attribute(kind, path, name string, old, next []byte) {
	p.Changes = append(p.Changes, Change{Kind: kind, Path: path, Xattr: name, Old: old, OldSHA256: SHA256(old), New: next})
}

func (p *Plan) Head(name, old, next string) {
	p.Heads = append(p.Heads, Head{Name: name, Old: old, New: next})
}

// StateDirectory holds, in a service root, a relocation in progress and the record of every relocation.
const StateDirectory = "relocation"

// ApplyingName exists in StateDirectory from the commit of a relocation until the move is recorded or undone. It holds
// the relocation's token: every open of the root refuses while it exists, but in the process that called AllowCheck
// with that token, which is relocate checking the root it is moving.
const ApplyingName = "applying"

var (
	checkMu    sync.Mutex
	checkToken string
)

// AllowCheck lets this process open a root whose relocation gate holds token, until the answered function is called.
// Only relocate calls it, for the check that the moved root opens; an ABCP never does, so it stays out.
func AllowCheck(token string) func() {
	checkMu.Lock()
	checkToken = token
	checkMu.Unlock()
	return func() {
		checkMu.Lock()
		checkToken = ""
		checkMu.Unlock()
	}
}

func allowedToken() string {
	checkMu.Lock()
	defer checkMu.Unlock()
	return checkToken
}
