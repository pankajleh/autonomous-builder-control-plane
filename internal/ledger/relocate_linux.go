//go:build linux

package ledger

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
)

// Anchor kinds a run's ledger keeps beside it (docs/plans/relocate-service-root.md).
const (
	AnchorRunTransitionAuthority = "ledger-run-transition-authority"
	AnchorRunTransitionRegistry  = "ledger-run-transition-registry"
	AnchorRunTransitionLock      = "ledger-run-transition-lock"
)

// RunTransitionAuthorityXattr names the extended attribute on a ledger's directory that binds its run-transition locks.
func RunTransitionAuthorityXattr(ledgerPath string) string {
	return runTransitionAuthorityName(filepath.Base(ledgerPath))
}

// RunTransitionRelocationPlan reads the run-transition anchors beside one ledger (the authority on its directory, the
// lock registry and each lock file), checks each against the objects it names (t.Old) and encodes it again for their
// relocated identities (t.New). A ledger that never took a transition lease answers an empty plan.
func RunTransitionRelocationPlan(ledgerPath string, t anchor.Translator) (anchor.Plan, error) {
	var plan anchor.Plan
	parent := filepath.Dir(ledgerPath)
	name := RunTransitionAuthorityXattr(ledgerPath)
	directoryPath := ledgerPath + ".run-locks"
	registryPath := filepath.Join(directoryPath, runTransitionRegistryName)
	data, found, err := anchor.Xattr(parent, name)
	if err != nil {
		return plan, err
	}
	if !found {
		if _, statErr := os.Lstat(directoryPath); !errors.Is(statErr, os.ErrNotExist) {
			return plan, anchor.Unexpected("%s has run-transition locks but no authority", parent)
		}
		return plan, nil
	}
	authority, err := decodeRunTransitionAuthority(data)
	if err != nil || authority.state != 2 {
		return plan, anchor.Unexpected("%s's run-transition authority is not established: open the run's ledger with the current ABCP once", parent)
	}
	translate := func(path string, dev, ino uint64) (uint64, uint64, error) {
		identity, err := anchor.Translate(t, path, anchor.Identity{Device: dev, Inode: ino})
		return identity.Device, identity.Inode, err
	}
	next := runTransitionAuthority{state: 2}
	for _, item := range []struct {
		path       string
		dev, ino   uint64
		newDev     *uint64
		newIno     *uint64
		descriptor string
	}{
		{parent, authority.parentDev, authority.parentIno, &next.parentDev, &next.parentIno, "directory"},
		{ledgerPath, authority.ledgerDev, authority.ledgerIno, &next.ledgerDev, &next.ledgerIno, "ledger"},
		{directoryPath, authority.directoryDev, authority.directoryIno, &next.directoryDev, &next.directoryIno, "locks"},
		{registryPath, authority.registryDev, authority.registryIno, &next.registryDev, &next.registryIno, "registry"},
	} {
		if *item.newDev, *item.newIno, err = translate(item.path, item.dev, item.ino); err != nil {
			return plan, err
		}
	}
	plan.Attribute(AnchorRunTransitionAuthority, parent, name, data, encodeRunTransitionAuthority(next))

	registry, err := anchor.ReadFile(registryPath, int64(len(runTransitionRegistryHead)+maxLedgerRecords*runTransitionRecordSize))
	if err != nil {
		return plan, err
	}
	if len(registry) < len(runTransitionRegistryHead) || string(registry[:len(runTransitionRegistryHead)]) != runTransitionRegistryHead ||
		(len(registry)-len(runTransitionRegistryHead))%runTransitionRecordSize != 0 {
		return plan, anchor.Unexpected("%s is not a run-transition registry", registryPath)
	}
	nextRegistry := append([]byte(nil), registry[:len(runTransitionRegistryHead)]...)
	locks := map[string]bool{}
	for offset := len(runTransitionRegistryHead); offset < len(registry); offset += runTransitionRecordSize {
		identity, err := decodeRunTransitionIdentity(registry[offset:offset+runTransitionRecordSize], false)
		if err != nil {
			return plan, anchor.Unexpected("%s holds a record that does not check", registryPath)
		}
		lockName := hex.EncodeToString(identity.digest[:]) + ".lock"
		if locks[lockName] {
			return plan, anchor.Unexpected("%s names %s twice", registryPath, lockName)
		}
		locks[lockName] = true
		lockPath := filepath.Join(directoryPath, lockName)
		updated := identity
		if updated.dev, updated.ino, err = translate(lockPath, identity.dev, identity.ino); err != nil {
			return plan, err
		}
		nextRegistry = append(nextRegistry, encodeRunTransitionIdentity(updated, false)...)
		current, err := anchor.ReadFile(lockPath, int64(runTransitionLockSize))
		if err != nil {
			return plan, err
		}
		if !bytes.Equal(current, encodeRunTransitionIdentity(identity, true)) {
			return plan, anchor.Unexpected("%s is not the identity its registry records", lockPath)
		}
		plan.File(AnchorRunTransitionLock, lockPath, current, encodeRunTransitionIdentity(updated, true))
	}
	plan.File(AnchorRunTransitionRegistry, registryPath, registry, nextRegistry)
	entries, err := os.ReadDir(directoryPath)
	if err != nil {
		return plan, err
	}
	for _, entry := range entries {
		if entry.Name() != runTransitionRegistryName && !locks[entry.Name()] {
			return plan, anchor.Unexpected("%s holds %s, which its registry does not name", directoryPath, entry.Name())
		}
	}
	return plan, nil
}

// VerifyRelocatedLedger opens a run's ledger by its registered generation, as the read model does, reads it whole, and
// checks its run-transition namespace and every lock its registry names, writing nothing.
func VerifyRelocatedLedger(path string, generation PhysicalGeneration) (resultErr error) {
	l, err := OpenRegisteredJSONLLedger(path, generation)
	if err != nil {
		return fmt.Errorf("open the ledger by its registered generation: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, l.Close()) }()
	if _, _, err := l.Snapshot(); err != nil {
		return fmt.Errorf("read the ledger: %w", err)
	}
	if _, found, err := anchor.Xattr(filepath.Dir(path), RunTransitionAuthorityXattr(path)); err != nil || !found {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	namespace, err := l.ensureRunTransitionNamespaceLocked()
	if err != nil {
		return fmt.Errorf("open the ledger's run-transition locks: %w", err)
	}
	if err := lockLedgerFile(namespace.registry, ledgerFileLockWait); err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, unlockLedgerFile(namespace.registry)) }()
	identities, err := readRunTransitionRegistry(namespace.registry)
	if err != nil {
		return err
	}
	digests := make([][sha256.Size]byte, 0, len(identities))
	for digest := range identities {
		digests = append(digests, digest)
	}
	sort.Slice(digests, func(i, j int) bool { return bytes.Compare(digests[i][:], digests[j][:]) < 0 })
	for _, digest := range digests {
		name := hex.EncodeToString(digest[:]) + ".lock"
		file, err := anchor.OpenNoFollow(filepath.Join(path+".run-locks", name))
		if err != nil {
			return err
		}
		verifyErr := verifyRunTransitionLock(namespace, name, file, identities[digest])
		if closeErr := file.Close(); verifyErr != nil || closeErr != nil {
			return errors.Join(fmt.Errorf("check run-transition lock %s", name), verifyErr, closeErr)
		}
	}
	return l.verifyRunTransitionNamespaceLocked(namespace)
}
