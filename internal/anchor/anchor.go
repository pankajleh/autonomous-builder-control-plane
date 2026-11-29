// Package anchor is what moving a service root to another disk needs from the packages that keep identity anchors:
// records of a directory's or file's device and inode, checked whenever ABCP opens what they protect
// (docs/plans/relocate-service-root.md). Each owning package reads its own anchors, checks them against the objects they
// name and encodes them again for the objects' new identities; this package carries the identities, the changes and the
// gate that keeps ABCP out of a root while its anchors are being swapped.
package anchor

import (
	"errors"
	"fmt"
	"os"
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
// file when Xattr is set.
type Change struct {
	Kind  string
	Path  string
	Xattr string
	Old   []byte
	New   []byte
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

func (p *Plan) File(kind, path string, old, next []byte) {
	p.Changes = append(p.Changes, Change{Kind: kind, Path: path, Old: old, New: next})
}

func (p *Plan) Attribute(kind, path, name string, old, next []byte) {
	p.Changes = append(p.Changes, Change{Kind: kind, Path: path, Xattr: name, Old: old, New: next})
}

func (p *Plan) Head(name, old, next string) {
	p.Heads = append(p.Heads, Head{Name: name, Old: old, New: next})
}

// StateDirectory holds, in a service root, a relocation in progress and the record of every relocation.
const StateDirectory = "relocation"

// ApplyingName exists in StateDirectory from the commit of a relocation until its anchors are all in place.
const ApplyingName = "applying"
