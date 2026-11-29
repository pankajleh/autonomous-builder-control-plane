//go:build linux

package runtimecatalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
)

// Anchor kinds the runtime catalog keeps (docs/plans/relocate-service-root.md).
const (
	AnchorRootGeneration    = "catalog-root-generation"
	AnchorRunAuthority      = "catalog-run-authority"
	AnchorRunNamespaces     = "catalog-run-namespaces"
	AnchorRunIdentity       = "catalog-run-identity"
	AnchorRunRegistration   = "catalog-run-registration"
	RootGenerationXattr     = catalogRootAuthorityXattr
	RunAuthorityXattr       = catalogRunAuthorityXattr
	RunNamespaceHistoryName = runGenerationsName
)

// RelocatedRun is one run's registration as the catalog holds it and as the relocation writes it.
type RelocatedRun struct {
	Component string
	Old, New  RunRegistrationV1
}

// RelocationPlan reads every catalog anchor in root, checks each against the objects it names (t.Old), and encodes it
// again for their identities once relocated (t.New), with the catalog's own encoders. A root whose catalog was never
// created answers an empty plan. A prepared, legacy or partial authority is refused: start the current ABCP once.
func RelocationPlan(root string, t anchor.Translator) (anchor.Plan, []RelocatedRun, error) {
	var plan anchor.Plan
	rootData, found, err := anchor.Xattr(root, catalogRootAuthorityXattr)
	if err != nil {
		return plan, nil, err
	}
	if !found {
		if _, statErr := os.Lstat(filepath.Join(root, "catalog")); errors.Is(statErr, os.ErrNotExist) {
			return plan, nil, nil
		}
		return plan, nil, anchor.Unexpected("the catalog has no root generation")
	}
	if _, legacy, err := anchor.Xattr(root, catalogRunAuthorityXattr); err != nil || legacy {
		return plan, nil, anchor.Unexpected("the catalog's run authority is still on the service root: start the current ABCP once, then stop it")
	}
	rootAuthority, err := decodeCatalogRootGeneration(rootData)
	if err != nil || rootAuthority.state != catalogGenerationReadyV2 {
		return plan, nil, anchor.Unexpected("the catalog's root generation is not established (state %d): start the current ABCP once", rootAuthority.state)
	}
	paths := []string{
		filepath.Join(root, "catalog"), filepath.Join(root, "catalog", "runs"), filepath.Join(root, "active"),
		filepath.Join(root, "config"), filepath.Join(root, "catalog", ".lock"), filepath.Join(root, "catalog", runGenerationsName),
	}
	newRoot, err := anchor.Translate(t, root, anchor.Identity{Device: rootAuthority.rootDevice, Inode: rootAuthority.rootInode})
	if err != nil {
		return plan, nil, err
	}
	next := catalogRootGeneration{state: catalogGenerationReadyV2, rootDevice: newRoot.Device, rootInode: newRoot.Inode}
	for index, path := range paths {
		object := rootAuthority.objects[index]
		identity, err := anchor.Translate(t, path, anchor.Identity{Device: object.device, Inode: object.inode})
		if err != nil {
			return plan, nil, err
		}
		next.objects[index] = catalogObjectIdentity{device: identity.Device, inode: identity.Inode}
	}
	plan.Attribute(AnchorRootGeneration, root, catalogRootAuthorityXattr, rootData, encodeCatalogRootGeneration(next))

	historyPath := paths[5]
	oldHistory := rootAuthority.objects[5]
	oldCatalog := &Catalog{rootDev: rootAuthority.rootDevice, rootIno: rootAuthority.rootInode,
		runGenerations: catalogNamespacePin{dev: oldHistory.device, ino: oldHistory.inode}}
	newCatalog := &Catalog{rootDev: next.rootDevice, rootIno: next.rootInode,
		runGenerations: catalogNamespacePin{dev: next.objects[5].device, ino: next.objects[5].inode}}
	runsPath := paths[1]
	authorityData, found, err := anchor.Xattr(runsPath, catalogRunAuthorityXattr)
	if err != nil || !found {
		return plan, nil, anchor.Unexpected("catalog/runs has no run authority")
	}
	authority, err := decodeCatalogRunAuthority(authorityData, oldCatalog)
	if err != nil || authority.State != catalogRunStateEstablished {
		return plan, nil, anchor.Unexpected("the catalog's run authority does not check or is not established: start the current ABCP once")
	}
	history, err := anchor.ReadFile(historyPath, int64(maxRunGenerationsBytes))
	if err != nil {
		return plan, nil, err
	}
	var newHistory bytes.Buffer
	offset, prior, newPrior := 0, "", ""
	components := map[string]bool{}
	for sequence := 1; sequence <= authority.IssuanceCount; sequence++ {
		end := bytes.IndexByte(history[offset:], '\n')
		if end < 1 {
			return plan, nil, anchor.Unexpected("catalog run history ends before record %d", sequence)
		}
		line := history[offset : offset+end]
		record, legacy, err := parseRunNamespaceGeneration(line, sequence, prior)
		if err != nil || components[record.component] {
			return plan, nil, anchor.Unexpected("catalog run history record %d does not check", sequence)
		}
		components[record.component] = true
		runPath := filepath.Join(runsPath, record.component)
		attemptsPath := filepath.Join(runPath, "attempts")
		identityPath := filepath.Join(runPath, runNamespaceIdentityName)
		newRun, err := anchor.Translate(t, runPath, anchor.Identity{Device: record.runDev, Inode: record.runIno})
		if err != nil {
			return plan, nil, err
		}
		newAttempts, err := anchor.Translate(t, attemptsPath, anchor.Identity{Device: record.attemptsDev, Inode: record.attemptsIno})
		if err != nil {
			return plan, nil, err
		}
		identityData, err := anchor.ReadFile(identityPath, MaxRegistrationSize)
		if err != nil {
			return plan, nil, err
		}
		if !bytes.Equal(identityData, record.identityBytes) {
			return plan, nil, anchor.Unexpected("%s is not the identity its history records", identityPath)
		}
		identity := runNamespaceIdentityV1{Kind: "RuntimeCatalogRunNamespaceIdentityV1", SchemaVersion: 1, RunComponent: record.component,
			RunDevice: newRun.Device, RunInode: newRun.Inode, AttemptsDevice: newAttempts.Device, AttemptsInode: newAttempts.Inode}
		newIdentity, err := canonicalJSON(identity)
		if err != nil {
			return plan, nil, err
		}
		var newLine []byte
		if legacy {
			newLine = bytes.TrimSuffix(newIdentity, []byte("\n"))
		} else {
			newIdentityFile, err := anchor.Translate(t, identityPath, anchor.Identity{Device: record.identityDev, Inode: record.identityIno})
			if err != nil {
				return plan, nil, err
			}
			generation := runNamespaceGenerationV2{Kind: "RuntimeCatalogRunNamespaceGenerationV2", SchemaVersion: 2, Sequence: sequence,
				PriorRecordSHA256: newPrior, RunComponent: record.component, RunDevice: newRun.Device, RunInode: newRun.Inode,
				AttemptsDevice: newAttempts.Device, AttemptsInode: newAttempts.Inode,
				IdentityDevice: newIdentityFile.Device, IdentityInode: newIdentityFile.Inode, IdentitySHA256: sha256Bytes(newIdentity)}
			if newLine, err = marshalRunNamespaceGeneration(generation); err != nil {
				return plan, nil, err
			}
		}
		plan.File(AnchorRunIdentity, identityPath, identityData, newIdentity)
		newHistory.Write(newLine)
		newHistory.WriteByte('\n')
		prior = catalogRunRecordDigest(prior, line)
		newPrior = catalogRunRecordDigest(newPrior, newLine)
		offset += end + 1
	}
	if prior != authority.IssuanceFinalRecordSHA256 || offset != len(history) {
		return plan, nil, anchor.Unexpected("the catalog run history does not end at its authority's head (a partial tail: start the current ABCP once)")
	}
	names, err := directoryNamesAt(runsPath)
	if err != nil {
		return plan, nil, err
	}
	if len(names) != len(components) {
		return plan, nil, anchor.Unexpected("catalog/runs holds %d entries for %d issued runs (an unfinished issuance: start the current ABCP once)", len(names), len(components))
	}
	for _, name := range names {
		if !components[name] {
			return plan, nil, anchor.Unexpected("catalog/runs/%s was never issued", name)
		}
	}
	plan.File(AnchorRunNamespaces, historyPath, history, newHistory.Bytes())
	_, newAuthority, err := makeCatalogRunAuthority(newCatalog, catalogRunStateEstablished, authority.IssuanceCount, newPrior, nil)
	if err != nil {
		return plan, nil, err
	}
	plan.Attribute(AnchorRunAuthority, runsPath, catalogRunAuthorityXattr, authorityData, newAuthority)
	plan.Head(AnchorRunNamespaces, fmt.Sprintf("%d:%s", authority.IssuanceCount, prior), fmt.Sprintf("%d:%s", authority.IssuanceCount, newPrior))

	for _, directory := range []string{filepath.Join(root, "catalog"), runsPath, filepath.Join(root, "active"), filepath.Join(root, "config")} {
		if err := refuseTemporaries(directory); err != nil {
			return plan, nil, err
		}
	}
	sorted := make([]string, 0, len(components))
	for component := range components {
		sorted = append(sorted, component)
	}
	sort.Strings(sorted)
	var runs []RelocatedRun
	for _, component := range sorted {
		runPath := filepath.Join(runsPath, component)
		if err := refuseTemporaries(runPath); err != nil {
			return plan, nil, err
		}
		if err := refuseTemporaries(filepath.Join(runPath, "attempts")); err != nil {
			return plan, nil, err
		}
		recordPath := filepath.Join(runPath, "run.json")
		data, err := anchor.ReadFile(recordPath, MaxRegistrationSize)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
			continue // A namespace issued before its registration was written: nothing records a ledger yet.
		}
		if err != nil {
			return plan, nil, err
		}
		var old RunRegistrationV1
		if decodeCanonical(data, &old) != nil || validateRunRegistration(old) != nil || storageComponent(old.RunID) != component {
			return plan, nil, anchor.Unexpected("%s does not check", recordPath)
		}
		generation := old.LedgerGeneration
		parent, err := anchor.Translate(t, filepath.Dir(old.CanonicalLedgerPath), anchor.Identity{Device: generation.ParentDevice, Inode: generation.ParentInode})
		if err != nil {
			return plan, nil, err
		}
		file, err := anchor.Translate(t, old.CanonicalLedgerPath, anchor.Identity{Device: generation.FileDevice, Inode: generation.FileInode})
		if err != nil {
			return plan, nil, err
		}
		updated := old
		updated.LedgerGeneration = LedgerGenerationV1{Kind: "LedgerGenerationV1", ParentDevice: parent.Device, ParentInode: parent.Inode,
			FileDevice: file.Device, FileInode: file.Inode}
		encoded, err := canonicalJSON(updated)
		if err != nil {
			return plan, nil, err
		}
		plan.File(AnchorRunRegistration, recordPath, data, encoded)
		runs = append(runs, RelocatedRun{Component: component, Old: old, New: updated})
	}
	return plan, runs, nil
}

func refuseTemporaries(directory string) error {
	names, err := directoryNamesAt(directory)
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.HasPrefix(name, ".tmp-v1-") || name == runNamespacePreparedName {
			return anchor.Unexpected("%s holds an unfinished write (%s): start the current ABCP once, then stop it", directory, name)
		}
	}
	return nil
}

func directoryNamesAt(path string) ([]string, error) {
	file, err := anchor.OpenNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	names, err := directoryNamesRaw(int(file.Fd())) // never directoryNames: it removes temporaries, and planning only reads
	if err != nil {
		return nil, anchor.Unexpected("%s cannot be listed", path)
	}
	return names, nil
}

// VerifyRelocated opens root as ABCP does and reads every run's registration and every attempt, through the catalog's
// own checks. It answers the registrations.
func VerifyRelocated(root string) ([]RunRegistrationV1, error) {
	catalog, err := Open(root)
	if err != nil {
		return nil, fmt.Errorf("open the runtime catalog: %w", err)
	}
	defer catalog.Close()
	var runs []RunRegistrationV1
	after := ""
	for {
		page, more, err := catalog.ListRuns(after, MaxCatalogPageSize)
		if err != nil {
			return nil, fmt.Errorf("list the catalog's runs: %w", err)
		}
		runs = append(runs, page...)
		if !more || len(page) == 0 {
			break
		}
		after = page[len(page)-1].RunID
	}
	for _, run := range runs {
		if _, err := catalog.ReadRun(run.RunID); err != nil {
			return nil, fmt.Errorf("read run %s: %w", run.RunID, err)
		}
		attempts, err := catalog.attemptIDs(run.RunID)
		if err != nil {
			return nil, fmt.Errorf("list run %s's attempts: %w", run.RunID, err)
		}
		for _, attempt := range attempts {
			if _, err := catalog.ReadAttempt(run.RunID, attempt); err != nil {
				return nil, fmt.Errorf("read run %s's attempt %s: %w", run.RunID, attempt, err)
			}
		}
	}
	return runs, nil
}

func (c *Catalog) attemptIDs(runID string) (ids []string, resultErr error) {
	lockFD, err := c.acquireLock()
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, c.releaseLock(lockFD)) }()
	namespace, err := c.openRunNamespace(runID)
	if err != nil {
		return nil, err
	}
	defer namespace.Close()
	names, err := directoryNames(namespace.attemptsFD)
	if err != nil {
		return nil, ErrIntegrity
	}
	for _, name := range names {
		data, err := readProtectedAt(namespace.attemptsFD, name, MaxRegistrationSize)
		if err != nil {
			return nil, err
		}
		var registration AttemptRegistrationV1
		if json.Unmarshal(data, &registration) != nil || registration.AttemptID == "" {
			return nil, ErrIntegrity
		}
		ids = append(ids, registration.AttemptID)
	}
	return ids, namespace.verify()
}
