//go:build linux

package actioncontrol

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
)

// Anchor kinds the action journal and the read-model resource guard keep (docs/plans/relocate-service-root.md).
const (
	AnchorJournalRootGeneration = "journal-root-generation"
	AnchorJournalRunAuthority   = "journal-run-authority"
	AnchorJournalIdentity       = "journal-namespace-identity"
	AnchorJournalRunGenerations = "journal-run-generations"
	AnchorJournalShardRegistry  = "journal-shard-registry"
	AnchorJournalShardAuthority = "journal-shard-authority"
	AnchorJournalShardIssuance  = "journal-shard-issuance"
	AnchorResourceGeneration    = "resource-root-generation"
	AnchorResourceIdentity      = "resource-directory-identity"
	AnchorResourceSlots         = "resource-slot-identities"
	ResourceGuardDirectory      = resourceGuardDirectory
	JournalRootXattr            = journalRootAuthorityXattr
	JournalRunsXattr            = journalRunAuthorityXattr
	ResourceRootXattr           = resourceRootAuthorityXattr
)

func objectPath(root, parent, name string) string {
	if parent == "." {
		return filepath.Join(root, name)
	}
	return filepath.Join(root, filepath.FromSlash(parent), name)
}

func translateObjects(root string, t anchor.Translator, objects []rootGenerationObjectIdentityV1) ([]rootGenerationObjectIdentityV1, error) {
	result := make([]rootGenerationObjectIdentityV1, len(objects))
	for index, object := range objects {
		identity, err := anchor.Translate(t, objectPath(root, object.Parent, object.Name), anchor.Identity{Device: object.Device, Inode: object.Inode})
		if err != nil {
			return nil, err
		}
		object.Device, object.Inode = identity.Device, identity.Inode
		result[index] = object
	}
	return result, nil
}

func encodeNamespaceIdentity(name, objectType string, identity anchor.Identity) ([]byte, error) {
	data, err := json.Marshal(namespaceIdentityV1{Kind: "ActionNamespaceIdentityV1", SchemaVersion: 1, Name: name,
		ObjectType: objectType, Device: identity.Device, Inode: identity.Inode})
	if err != nil || len(data) > namespaceIdentityMaxBytes {
		return nil, ErrIntegrity
	}
	return data, nil
}

// identityPair re-encodes the identity file that anchors objects[index] (recorded at objects[index+1]).
func identityPair(plan *anchor.Plan, root string, oldObjects, newObjects []rootGenerationObjectIdentityV1, index int) error {
	object, identityObject := oldObjects[index], oldObjects[index+1]
	path := objectPath(root, identityObject.Parent, identityObject.Name)
	current, err := anchor.ReadFile(path, namespaceIdentityMaxBytes)
	if err != nil {
		return err
	}
	expected, err := encodeNamespaceIdentity(object.Name, object.ObjectType, anchor.Identity{Device: object.Device, Inode: object.Inode})
	if err != nil || !bytes.Equal(current, expected) {
		return anchor.Unexpected("%s is not the identity its authority records", path)
	}
	next, err := encodeNamespaceIdentity(object.Name, object.ObjectType, anchor.Identity{Device: newObjects[index].Device, Inode: newObjects[index].Inode})
	if err != nil {
		return err
	}
	plan.File(AnchorJournalIdentity, path, current, next)
	return nil
}

func readAuthority(path, name, kind string, root anchor.Identity) (rootGenerationAuthorityV1, []byte, error) {
	data, found, err := anchor.Xattr(path, name)
	if err != nil {
		return rootGenerationAuthorityV1{}, nil, err
	}
	if !found {
		return rootGenerationAuthorityV1{}, nil, anchor.Unexpected("%s has no %s", path, name)
	}
	authority, _, established, err := decodeRootGenerationAuthority(data, kind, root.Device, root.Inode)
	if err != nil {
		return rootGenerationAuthorityV1{}, nil, anchor.Unexpected("%s's %s does not check against the root", path, name)
	}
	if !established {
		return rootGenerationAuthorityV1{}, nil, anchor.Unexpected("%s's %s is %s, not established: start the current ABCP once, then stop it", path, name, authority.State)
	}
	return authority, data, nil
}

// chainedLines checks a JSONL issuance history whose records chain by the SHA-256 of the line before, ending at final
// after count records with nothing after them, and answers its lines; check sees each line with the prior digest it
// must name.
func chainedLines(path string, data []byte, count int, final string, maximum int, check func(sequence int, line []byte, prior string) error) ([][]byte, error) {
	lines := make([][]byte, 0, count)
	offset, prior := 0, ""
	for sequence := 1; sequence <= count; sequence++ {
		end := bytes.IndexByte(data[offset:], '\n')
		if end < 1 || end > maximum {
			return nil, anchor.Unexpected("%s ends before record %d", path, sequence)
		}
		line := data[offset : offset+end]
		if err := check(sequence, line, prior); err != nil {
			return nil, err
		}
		lines = append(lines, line)
		prior = sha256Hex(line)
		offset += end + 1
	}
	if prior != final || offset != len(data) {
		return nil, anchor.Unexpected("%s does not end at its authority's head (a partial tail: start the current ABCP once)", path)
	}
	return lines, nil
}

// chain encodes records as a JSONL history chained by the SHA-256 of the line before, and answers it with its head.
func chain[T any](records []T, setPrior func(*T, string), valid func(T) error) ([]byte, string, error) {
	var next bytes.Buffer
	prior := ""
	for _, record := range records {
		setPrior(&record, prior)
		if valid(record) != nil {
			return nil, "", ErrIntegrity
		}
		encoded, err := json.Marshal(record)
		if err != nil {
			return nil, "", ErrIntegrity
		}
		next.Write(encoded)
		next.WriteByte('\n')
		prior = sha256Hex(encoded)
	}
	return next.Bytes(), prior, nil
}

func listNames(path string) ([]string, error) {
	file, err := anchor.OpenNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	names, err := file.Readdirnames(-1)
	if err != nil {
		return nil, anchor.Unexpected("%s cannot be listed", path)
	}
	sort.Strings(names)
	return names, nil
}

// JournalRelocationPlan reads every action-journal anchor in root, checks each against the objects it names (t.Old) and
// encodes it again for their relocated identities (t.New), with the journal's own encoders. A root whose journal was
// never created answers an empty plan.
func JournalRelocationPlan(root string, t anchor.Translator) (anchor.Plan, error) {
	var plan anchor.Plan
	data, found, err := anchor.Xattr(root, journalRootAuthorityXattr)
	if err != nil {
		return plan, err
	}
	if !found {
		for _, name := range []string{"actions", actionsIdentityName} {
			if _, statErr := os.Lstat(filepath.Join(root, name)); !errors.Is(statErr, os.ErrNotExist) {
				return plan, anchor.Unexpected("the action journal has no root generation")
			}
		}
		return plan, nil
	}
	oldRoot, err := t.Old(root)
	if err != nil {
		return plan, err
	}
	newRoot, err := t.New(root)
	if err != nil {
		return plan, err
	}
	if err := refuseLegacyShardRecords(root); err != nil {
		return plan, err
	}
	authority, _, err := readAuthority(root, journalRootAuthorityXattr, journalRootAuthorityKind, oldRoot)
	if err != nil {
		return plan, err
	}
	if len(authority.Objects) != 8 {
		return plan, anchor.Unexpected("the action journal's root generation binds %d objects, not 8", len(authority.Objects))
	}
	objects, err := translateObjects(root, t, authority.Objects)
	if err != nil {
		return plan, err
	}
	_, next, err := makeRootGenerationAuthority(journalRootAuthorityKind, newRoot.Device, newRoot.Inode, objects)
	if err != nil {
		return plan, err
	}
	plan.Attribute(AnchorJournalRootGeneration, root, journalRootAuthorityXattr, data, next)
	for index := 0; index < len(objects); index += 2 {
		if err := identityPair(&plan, root, authority.Objects, objects, index); err != nil {
			return plan, err
		}
	}

	runAuthority, runData, err := readAuthority(root, journalRunAuthorityXattr, journalRunAuthorityKind, oldRoot)
	if err != nil {
		return plan, err
	}
	if len(runAuthority.Objects) != 2 || runAuthority.Objects[0].Name != runGenerationHistoryName {
		return plan, anchor.Unexpected("the action journal's run authority does not bind its history")
	}
	runObjects, err := translateObjects(root, t, runAuthority.Objects)
	if err != nil {
		return plan, err
	}
	actions := filepath.Join(root, "actions")
	historyPath := filepath.Join(actions, runGenerationHistoryName)
	history, err := anchor.ReadFile(historyPath, runGenerationHistoryMaxBytes)
	if err != nil {
		return plan, err
	}
	components := map[string]bool{}
	var records []runGenerationV1
	_, err = chainedLines(historyPath, history, runAuthority.IssuanceCount, runAuthority.IssuanceFinalRecordSHA256, runGenerationMaxBytes,
		func(sequence int, line []byte, prior string) error {
			var record runGenerationV1
			if json.Unmarshal(line, &record) != nil || validateRunGeneration(record) != nil || record.Sequence != sequence || record.PriorRecordSHA256 != prior {
				return anchor.Unexpected("%s record %d does not check", historyPath, sequence)
			}
			if canonical, err := json.Marshal(record); err != nil || !bytes.Equal(canonical, line) || components[record.StorageComponent] {
				return anchor.Unexpected("%s record %d is not canonical or repeats a run", historyPath, sequence)
			}
			components[record.StorageComponent] = true
			identity, err := anchor.Translate(t, filepath.Join(actions, record.StorageComponent), anchor.Identity{Device: record.DirectoryDevice, Inode: record.DirectoryInode})
			if err != nil {
				return err
			}
			record.DirectoryDevice, record.DirectoryInode = identity.Device, identity.Inode
			records = append(records, record)
			return nil
		})
	if err != nil {
		return plan, err
	}
	nextHistory, newFinal, err := chain(records, func(record *runGenerationV1, prior string) { record.PriorRecordSHA256 = prior }, validateRunGeneration)
	if err != nil {
		return plan, err
	}
	plan.File(AnchorJournalRunGenerations, historyPath, history, nextHistory)
	_, nextRun, err := makeRunGenerationAuthority(newRoot.Device, newRoot.Inode, runObjects, runAuthority.IssuanceCount, newFinal)
	if err != nil {
		return plan, err
	}
	plan.Attribute(AnchorJournalRunAuthority, root, journalRunAuthorityXattr, runData, nextRun)
	plan.Head(AnchorJournalRunGenerations, fmt.Sprintf("%d:%s", runAuthority.IssuanceCount, runAuthority.IssuanceFinalRecordSHA256),
		fmt.Sprintf("%d:%s", runAuthority.IssuanceCount, newFinal))
	if err := checkActionsEntries(actions, components); err != nil {
		return plan, err
	}
	if err := shardPlans(&plan, root, t, oldRoot, newRoot); err != nil {
		return plan, err
	}
	return plan, nil
}

func refuseLegacyShardRecords(root string) error {
	file, err := anchor.OpenNoFollow(root)
	if err != nil {
		return err
	}
	defer file.Close()
	attributes, err := anchor.UserXattrs(int(file.Fd()))
	if err != nil {
		return err
	}
	for name := range attributes {
		if strings.HasPrefix(name, "user.abcp.actioncontrol.journal-request-shard-") {
			return anchor.Unexpected("a request-index shard is still being created or held on the service root (%s): start the current ABCP once, then stop it", name)
		}
	}
	return nil
}

func checkActionsEntries(actions string, components map[string]bool) error {
	names, err := listNames(actions)
	if err != nil {
		return err
	}
	allowed := map[string]bool{".lock": true, lockIdentityName: true, requestIndexDirectory: true, requestIndexIdentityName: true,
		runGenerationHistoryName: true, runGenerationIdentityName: true}
	for _, name := range names {
		if allowed[name] {
			continue
		}
		if !components[name] {
			return anchor.Unexpected("actions/%s was never issued (an unfinished registration: start the current ABCP once)", name)
		}
		entries, err := listNames(filepath.Join(actions, name))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !segmentNamePattern.MatchString(entry) {
				return anchor.Unexpected("actions/%s/%s is an unfinished append: start the current ABCP once, then stop it", name, entry)
			}
		}
	}
	return nil
}

func shardPlans(plan *anchor.Plan, root string, t anchor.Translator, oldRoot, newRoot anchor.Identity) error {
	index := filepath.Join(root, "actions", requestIndexDirectory)
	names, err := listNames(index)
	if err != nil {
		return err
	}
	registryData, found, err := anchor.Xattr(index, requestShardRegistryXattr)
	if err != nil {
		return err
	}
	var set requestShardSet
	if found {
		var registry requestShardRegistryV1
		decoded, decodeErr := []byte(nil), error(nil)
		if json.Unmarshal(registryData, &registry) == nil {
			decoded, decodeErr = hex.DecodeString(registry.Established)
		}
		canonical, _ := json.Marshal(registry)
		if registry.Kind != requestShardRegistryKind || registry.SchemaVersion != 1 || registry.RootDevice != oldRoot.Device ||
			registry.RootInode != oldRoot.Inode || decodeErr != nil || len(decoded) != len(set) || !bytes.Equal(canonical, registryData) {
			return anchor.Unexpected("the request-index registry does not check against the root")
		}
		copy(set[:], decoded)
		registry.RootDevice, registry.RootInode = newRoot.Device, newRoot.Inode
		next, err := json.Marshal(registry)
		if err != nil {
			return err
		}
		plan.Attribute(AnchorJournalShardRegistry, index, requestShardRegistryXattr, registryData, next)
	}
	expected := map[string]bool{}
	for shard := 0; shard < RequestIndexShards; shard++ {
		if !set.has(shard) {
			continue
		}
		name := fmt.Sprintf("%02x", shard)
		expected[name], expected["."+name+".identity.json"] = true, true
		if err := shardPlan(plan, root, t, name, oldRoot, newRoot); err != nil {
			return err
		}
	}
	for _, name := range names {
		if !expected[name] {
			return anchor.Unexpected("actions/%s/%s is not a registered shard (an unfinished shard: start the current ABCP once)", requestIndexDirectory, name)
		}
	}
	return nil
}

func shardPlan(plan *anchor.Plan, root string, t anchor.Translator, name string, oldRoot, newRoot anchor.Identity) error {
	shard := filepath.Join(root, "actions", requestIndexDirectory, name)
	authority, data, err := readAuthority(shard, requestShardAuthorityXattr, journalShardAuthorityKind, oldRoot)
	if err != nil {
		return err
	}
	if len(authority.Objects) != 3 || authority.Objects[0].Name != name || authority.Objects[2].Name != requestIssuanceHistoryName {
		return anchor.Unexpected("shard %s's authority does not bind its directory, identity and history", name)
	}
	objects, err := translateObjects(root, t, authority.Objects)
	if err != nil {
		return err
	}
	if err := identityPair(plan, root, authority.Objects, objects, 0); err != nil {
		return err
	}
	historyPath := filepath.Join(shard, requestIssuanceHistoryName)
	history, err := anchor.ReadFile(historyPath, requestIssuanceHistoryMaxBytes)
	if err != nil {
		return err
	}
	lookups := map[string]bool{}
	var records []requestIssuanceV1
	_, err = chainedLines(historyPath, history, authority.IssuanceCount, authority.IssuanceFinalRecordSHA256, requestIssuanceMaxBytes,
		func(sequence int, line []byte, prior string) error {
			var record requestIssuanceV1
			if json.Unmarshal(line, &record) != nil || validateRequestIssuance(record) != nil || record.Sequence != sequence ||
				record.PriorRecordSHA256 != prior || !strings.HasPrefix(record.LookupKeySHA256, name) || lookups[record.LookupKeySHA256] {
				return anchor.Unexpected("%s record %d does not check", historyPath, sequence)
			}
			if canonical, err := json.Marshal(record); err != nil || !bytes.Equal(canonical, line) {
				return anchor.Unexpected("%s record %d is not canonical", historyPath, sequence)
			}
			lookups[record.LookupKeySHA256] = true
			identity, err := anchor.Translate(t, filepath.Join(shard, record.LookupKeySHA256+".json"), anchor.Identity{Device: record.IdentityDevice, Inode: record.IdentityInode})
			if err != nil {
				return err
			}
			record.IdentityDevice, record.IdentityInode = identity.Device, identity.Inode
			records = append(records, record)
			return nil
		})
	if err != nil {
		return err
	}
	next, prior, err := chain(records, func(record *requestIssuanceV1, prior string) { record.PriorRecordSHA256 = prior }, validateRequestIssuance)
	if err != nil {
		return err
	}
	plan.File(AnchorJournalShardIssuance, historyPath, history, next)
	_, nextAuthority, err := makeShardGenerationAuthority(newRoot.Device, newRoot.Inode, objects, authority.IssuanceCount, prior)
	if err != nil {
		return err
	}
	plan.Attribute(AnchorJournalShardAuthority, shard, requestShardAuthorityXattr, data, nextAuthority)
	plan.Head(AnchorJournalShardIssuance+"-"+name, fmt.Sprintf("%d:%s", authority.IssuanceCount, authority.IssuanceFinalRecordSHA256),
		fmt.Sprintf("%d:%s", authority.IssuanceCount, prior))
	entries, err := listNames(shard)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry != requestIssuanceHistoryName && !lookups[strings.TrimSuffix(entry, ".json")] {
			return anchor.Unexpected("actions/%s/%s/%s was never issued (an unfinished request: start the current ABCP once)", requestIndexDirectory, name, entry)
		}
	}
	return nil
}

// ResourceGuardRelocationPlan reads the read-model resource guard's anchors in root, checks each against the objects it
// names (t.Old) and encodes it again for their relocated identities (t.New). A root whose guard was never created
// answers an empty plan.
func ResourceGuardRelocationPlan(root string, t anchor.Translator) (anchor.Plan, error) {
	var plan anchor.Plan
	data, found, err := anchor.Xattr(root, resourceRootAuthorityXattr)
	if err != nil {
		return plan, err
	}
	if !found {
		for _, name := range []string{resourceGuardDirectory, resourceDirectoryAnchorName(resourceGuardDirectory)} {
			if _, statErr := os.Lstat(filepath.Join(root, name)); !errors.Is(statErr, os.ErrNotExist) {
				return plan, anchor.Unexpected("the read-model resource guard has no root generation")
			}
		}
		return plan, nil
	}
	oldRoot, err := t.Old(root)
	if err != nil {
		return plan, err
	}
	newRoot, err := t.New(root)
	if err != nil {
		return plan, err
	}
	authority, _, established, err := decodeResourceRootGeneration(data, oldRoot.Device, oldRoot.Inode)
	if err != nil {
		return plan, anchor.Unexpected("the read-model resource guard's root generation does not check against the root")
	}
	if !established {
		return plan, anchor.Unexpected("the read-model resource guard's root generation is not established: start the current ABCP once, then stop it")
	}
	objects, err := translateObjects(root, t, authority.Objects)
	if err != nil {
		return plan, err
	}
	_, next, err := makeResourceRootGenerationAuthority(newRoot.Device, newRoot.Inode, objects)
	if err != nil {
		return plan, err
	}
	plan.Attribute(AnchorResourceGeneration, root, resourceRootAuthorityXattr, data, next)
	// Objects 0..5 are three directories and their identity files; then each slot set's identity file and its slots.
	for index := 0; index < 6; index += 2 {
		object, identityObject := authority.Objects[index], authority.Objects[index+1]
		path := objectPath(root, identityObject.Parent, identityObject.Name)
		current, err := anchor.ReadFile(path, resourceDirectoryIdentityMaxBytes)
		if err != nil {
			return plan, err
		}
		encode := func(identity anchor.Identity) ([]byte, error) {
			return json.Marshal(resourceDirectoryIdentityV1{Kind: "ReadModelResourceDirectoryIdentityV1", SchemaVersion: 1, Name: object.Name,
				Device: identity.Device, Inode: identity.Inode})
		}
		if expected, err := encode(anchor.Identity{Device: object.Device, Inode: object.Inode}); err != nil || !bytes.Equal(expected, current) {
			return plan, anchor.Unexpected("%s is not the identity its authority records", path)
		}
		updated, err := encode(anchor.Identity{Device: objects[index].Device, Inode: objects[index].Inode})
		if err != nil {
			return plan, err
		}
		plan.File(AnchorResourceIdentity, path, current, updated)
	}
	offset := 6
	for _, resource := range []struct {
		name  string
		slots int
	}{{"ledger", GlobalLedgerSlots}, {"snapshot", GlobalSnapshotSlots}} {
		path := objectPath(root, authority.Objects[offset].Parent, authority.Objects[offset].Name)
		current, err := anchor.ReadFile(path, resourceSlotIdentityMaxBytes)
		if err != nil {
			return plan, err
		}
		encode := func(slots []rootGenerationObjectIdentityV1) ([]byte, error) {
			identity := resourceSlotIdentityV1{Kind: "ReadModelResourceSlotIdentityV1", SchemaVersion: 1, Resource: resource.name,
				Slots: make([]resourceSlotIdentityEntryV1, 0, len(slots))}
			for _, slot := range slots {
				identity.Slots = append(identity.Slots, resourceSlotIdentityEntryV1{Name: slot.Name, Device: slot.Device, Inode: slot.Inode})
			}
			return json.Marshal(identity)
		}
		slots := authority.Objects[offset+1 : offset+1+resource.slots]
		if expected, err := encode(slots); err != nil || !bytes.Equal(expected, current) {
			return plan, anchor.Unexpected("%s is not the slots its authority records", path)
		}
		updated, err := encode(objects[offset+1 : offset+1+resource.slots])
		if err != nil {
			return plan, err
		}
		plan.File(AnchorResourceSlots, path, current, updated)
		offset += 1 + resource.slots
	}
	return plan, nil
}

// VerifyRelocatedJournal opens the action journal in root as ABCP does: every run's directory, every shard and every
// issued request identity is checked against the anchors.
func VerifyRelocatedJournal(root string) error {
	journal, err := Open(root)
	if err != nil {
		return fmt.Errorf("open the action journal: %w", err)
	}
	return journal.Close()
}

// VerifyRelocatedResourceGuard opens the read-model resource guard in root as ABCP does.
func VerifyRelocatedResourceGuard(root string) error {
	guard, err := openResourceGuard(root)
	if err != nil {
		return fmt.Errorf("open the read-model resource guard: %w", err)
	}
	return guard.Close()
}
