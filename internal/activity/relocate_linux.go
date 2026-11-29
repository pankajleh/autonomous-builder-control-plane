//go:build linux

package activity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

// Anchor kinds the activity store keeps (docs/plans/relocate-service-root.md).
const (
	AnchorWitness  = "activity-namespace-witness"
	AnchorRegistry = "activity-initializations"
	AnchorSequence = "activity-sequence"
	AnchorLog      = "activity-log"
	AnchorLogHead  = "activity-log-anchor"
	AnchorSidecar  = "activity-sidecar-owner"
	// SidecarDirectory holds provider sidecars' runtime folders in the service root.
	SidecarDirectory = "activity-sidecars"
)

func physicalIDOf(identity anchor.Identity) string {
	return jsonDigest([]uint64{identity.Device, identity.Inode})
}

func relocatedGeneration(t anchor.Translator, path string) (string, error) {
	file, err := t.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	generation := generationFileID(file)
	if generation == "" {
		return "", anchor.Unexpected("%s has no birth time or inode generation on this filesystem", path)
	}
	return generation, nil
}

// RelocationPlan reads the activity store's anchors in the service root: its namespace witness, its initialization
// registry and sequence, each run's log (whose header and checksum chain carry the run's registration digest) and log
// anchor, and each provider sidecar's owner record. Each is checked against what it names (the identities by t.Old, the
// registrations by runs[run].Old) and encoded again for the relocated objects (t.New, t.Open) and registrations
// (runs[run].New). A root whose activity store was never created answers an empty plan.
func RelocationPlan(root string, runs map[string]runtimecatalog.RelocatedRun, t anchor.Translator) (anchor.Plan, error) {
	var plan anchor.Plan
	store := root + "/activity"
	witnessPath := store + ".namespace.json"
	_, storeErr := os.Lstat(store)
	_, witnessErr := os.Lstat(witnessPath)
	switch {
	case errors.Is(storeErr, os.ErrNotExist) && errors.Is(witnessErr, os.ErrNotExist):
	case storeErr != nil || witnessErr != nil:
		return plan, anchor.Unexpected("the activity store and its namespace witness are not both present")
	default:
		if err := storePlan(&plan, store, witnessPath, runs, t); err != nil {
			return plan, err
		}
	}
	if err := sidecarPlan(&plan, filepath.Join(root, SidecarDirectory), t); err != nil {
		return plan, err
	}
	return plan, nil
}

func storePlan(plan *anchor.Plan, store, witnessPath string, runs map[string]runtimecatalog.RelocatedRun, t anchor.Translator) error {
	witnessData, err := anchor.ReadFile(witnessPath, 1024)
	if err != nil {
		return err
	}
	var witness namespaceWitness
	if strictjson.Decode(witnessData, &witness) != nil || witness.Kind != "ActivityNamespaceV1" {
		return anchor.Unexpected("%s does not decode", witnessPath)
	}
	recorded := witness
	recorded.Checksum = ""
	if witness.Checksum != jsonDigest(recorded) {
		return anchor.Unexpected("%s does not check", witnessPath)
	}
	generation, err := relocatedGeneration(t, store)
	if err != nil {
		return err
	}
	expected := namespaceWitness{Kind: "ActivityNamespaceV1", Namespace: identity(store, generation)}
	expected.Checksum = jsonDigest(expected)
	nextWitness, _ := json.Marshal(expected)
	plan.File(AnchorWitness, witnessPath, witnessData, nextWitness)

	oldStore, err := t.Old(store)
	if err != nil {
		return err
	}
	newStore, err := t.New(store)
	if err != nil {
		return err
	}
	registryPath := filepath.Join(store, "initializations.json")
	registryData, err := anchor.ReadFile(registryPath, maxRegistryBytes)
	if err != nil {
		return err
	}
	var registry initializationRegistry
	if strictjson.Decode(registryData, &registry) != nil || registry.Runs == nil || registry.Namespace != identity(store, physicalIDOf(oldStore)) {
		return anchor.Unexpected("%s does not check against the activity folder", registryPath)
	}
	if canonical, err := json.Marshal(registry); err != nil || !bytes.Equal(canonical, registryData) {
		return anchor.Unexpected("%s is not canonical", registryPath)
	}
	byDigest := map[string]string{}
	next := initializationRegistry{Namespace: identity(store, physicalIDOf(newStore)), Runs: map[string]initializedRun{}}
	for run, record := range registry.Runs {
		relocated, known := runs[run]
		if !known {
			return anchor.Unexpected("activity knows run %s, which the catalog does not register", run)
		}
		if record.Registration != digest([]byte(jsonDigest(relocated.Old))) {
			return anchor.Unexpected("activity's registration digest for run %s is not the catalog's", run)
		}
		record.Registration = digest([]byte(jsonDigest(relocated.New)))
		next.Runs[run] = record
		byDigest[digest([]byte(run))] = run
	}
	nextRegistry, err := json.Marshal(next)
	if err != nil {
		return err
	}
	plan.File(AnchorRegistry, registryPath, registryData, nextRegistry)

	sequencePath := filepath.Join(store, "sequence")
	sequenceData, err := anchor.ReadFile(sequencePath, 256)
	if err != nil {
		return err
	}
	var sequence sequenceState
	if strictjson.Decode(sequenceData, &sequence) != nil || sequence.Registry != digest(registryData) || sequence.Checksum != sequenceChecksum(sequence) {
		return anchor.Unexpected("%s does not check against the registry", sequencePath)
	}
	if canonical, err := json.Marshal(sequence); err != nil || !bytes.Equal(canonical, sequenceData) {
		return anchor.Unexpected("%s is not canonical", sequencePath)
	}
	nextSequence := sequenceState{Next: sequence.Next, Registry: digest(nextRegistry)}
	nextSequence.Checksum = sequenceChecksum(nextSequence)
	nextSequenceData, _ := json.Marshal(nextSequence)
	plan.File(AnchorSequence, sequencePath, sequenceData, nextSequenceData)
	plan.Head(AnchorSequence, fmt.Sprintf("%d:%s", sequence.Next, sequence.Registry), fmt.Sprintf("%d:%s", nextSequence.Next, nextSequence.Registry))

	entries, err := os.ReadDir(store)
	if err != nil {
		return err
	}
	logs := map[string]bool{}
	anchors := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case name == ".lock" || name == "sequence" || name == "initializations.json":
		case strings.HasSuffix(name, ".jsonl.anchor.json") && len(name) == 64+len(".jsonl.anchor.json"):
			anchors[strings.TrimSuffix(name, ".anchor.json")] = true
		case strings.HasSuffix(name, ".jsonl") && len(name) == 64+len(".jsonl"):
			logs[name] = true
		default:
			return anchor.Unexpected("activity/%s is not part of the activity store (an unfinished write: start the current ABCP once)", name)
		}
	}
	names := make([]string, 0, len(logs))
	for name := range logs {
		if !anchors[name] {
			return anchor.Unexpected("activity/%s has no anchor", name)
		}
		names = append(names, name)
	}
	for name := range anchors {
		if !logs[name] {
			return anchor.Unexpected("activity/%s.anchor.json has no log", name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		run, known := byDigest[strings.TrimSuffix(name, ".jsonl")]
		if !known {
			return anchor.Unexpected("activity/%s belongs to no initialized run", name)
		}
		if err := logPlan(plan, filepath.Join(store, name), run, registry.Runs[run].Generation, runs[run], t); err != nil {
			return err
		}
	}
	return nil
}

func logPlan(plan *anchor.Plan, path, run, generation string, relocated runtimecatalog.RelocatedRun, t anchor.Translator) error {
	anchorPath := path + ".anchor.json"
	anchorData, err := anchor.ReadFile(anchorPath, 1024)
	if err != nil {
		return err
	}
	var head logAnchor
	if strictjson.Decode(anchorData, &head) != nil || head.Generation != generation || head.Bytes < 1 {
		return anchor.Unexpected("%s does not check", anchorPath)
	}
	if canonical, err := json.Marshal(head); err != nil || !bytes.Equal(canonical, anchorData) {
		return anchor.Unexpected("%s is not canonical", anchorPath)
	}
	// The log is checked and re-chained here, then again when it is written (Produce): a plan keeps no log's bytes.
	data, err := anchor.ReadFile(path, MaxBytes)
	if err != nil {
		return err
	}
	oldSHA := anchor.SHA256(data)
	_, anchoredTail, err := rechainLog(path, data, run, generation, relocated, head)
	data = nil
	if err != nil {
		return err
	}
	plan.LargeFile(AnchorLog, path, oldSHA, func() ([]byte, error) {
		data, err := anchor.ReadFile(path, MaxBytes)
		if err != nil {
			return nil, err
		}
		if anchor.SHA256(data) != oldSHA {
			return nil, anchor.Unexpected("%s changed after it was checked", path)
		}
		next, _, err := rechainLog(path, data, run, generation, relocated, head)
		return next, err
	})
	physical, err := relocatedGeneration(t, path)
	if err != nil {
		return err
	}
	nextAnchor, _ := json.Marshal(logAnchor{Generation: head.Generation, Physical: physical, Bytes: head.Bytes, Tail: anchoredTail, Ordinal: head.Ordinal})
	plan.File(AnchorLogHead, anchorPath, anchorData, nextAnchor)
	return nil
}

// rechainLog checks one run's log against its anchor and its registration as the catalog held it, and answers the log
// with the relocated registration in its header and its checksum chain computed again, and the new chain head at the
// anchor's length.
func rechainLog(path string, data []byte, run, generation string, relocated runtimecatalog.RelocatedRun, head logAnchor) ([]byte, string, error) {
	if head.Bytes > int64(len(data)) {
		return nil, "", anchor.Unexpected("%s is shorter than its anchor", path)
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), 32<<10)
	var next bytes.Buffer
	next.Grow(len(data))
	if !scanner.Scan() {
		return nil, "", anchor.Unexpected("%s has no header", path)
	}
	var header logHeader
	if strictjson.Decode(scanner.Bytes(), &header) != nil || header.Run != run || header.Generation != generation ||
		header.Registration != jsonDigest(relocated.Old) {
		return nil, "", anchor.Unexpected("%s's header is not run %s's registration", path, run)
	}
	if canonical, _ := json.Marshal(header); !bytes.Equal(canonical, scanner.Bytes()) {
		return nil, "", anchor.Unexpected("%s's header is not canonical", path)
	}
	header.Registration = jsonDigest(relocated.New)
	nextHeader, _ := json.Marshal(header)
	next.Write(nextHeader)
	next.WriteByte('\n')
	tail, nextTail := digest(scanner.Bytes()), digest(nextHeader)
	consumed := int64(len(scanner.Bytes()) + 1)
	anchoredTail := ""
	if consumed == head.Bytes {
		if tail != head.Tail || head.Ordinal != 0 {
			return nil, "", anchor.Unexpected("%s does not end where its anchor says", path)
		}
		anchoredTail = nextTail
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		consumed += int64(len(line) + 1)
		var record logRecord
		if strictjson.Decode(line, &record) != nil {
			return nil, "", anchor.Unexpected("%s holds a record that does not decode", path)
		}
		if canonical, _ := json.Marshal(record); !bytes.Equal(canonical, line) {
			return nil, "", anchor.Unexpected("%s holds a record that is not canonical", path)
		}
		checksum := record.Checksum
		record.Checksum = ""
		if checksum != identity(tail, jsonDigest(record)) {
			return nil, "", anchor.Unexpected("%s's checksum chain does not check", path)
		}
		record.Checksum = identity(nextTail, jsonDigest(record))
		encoded, _ := json.Marshal(record)
		next.Write(encoded)
		next.WriteByte('\n')
		tail, nextTail = checksum, record.Checksum
		if consumed == head.Bytes {
			if tail != head.Tail {
				return nil, "", anchor.Unexpected("%s does not end where its anchor says", path)
			}
			anchoredTail = nextTail
		}
	}
	if scanner.Err() != nil || consumed != int64(len(data)) || anchoredTail == "" || next.Len() != len(data) {
		return nil, "", anchor.Unexpected("%s does not end where its anchor says", path)
	}
	return next.Bytes(), anchoredTail, nil
}

func sidecarPlan(plan *anchor.Plan, directory string, t anchor.Translator) error {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var oldNamespace, newNamespace string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "sidecar-") {
			continue
		}
		path := filepath.Join(directory, entry.Name(), "owner.json")
		data, err := anchor.ReadFile(path, 1024)
		if errors.Is(err, os.ErrNotExist) {
			continue // ABCP never adopts or deletes a runtime folder without its owner record; nothing to rewrite.
		}
		if err != nil {
			return err
		}
		if oldNamespace == "" {
			oldIdentity, err := t.Old(directory)
			if err != nil {
				return err
			}
			newIdentity, err := t.New(directory)
			if err != nil {
				return err
			}
			oldNamespace, newNamespace = identity(directory, physicalIDOf(oldIdentity)), identity(directory, physicalIDOf(newIdentity))
		}
		var owner runtimeOwner
		if strictjson.Decode(data, &owner) != nil || owner.Kind != "ActivitySidecarRuntimeV1" || owner.Directory != entry.Name() {
			return anchor.Unexpected("%s does not decode", path)
		}
		checksum := owner.Checksum
		owner.Checksum = ""
		if checksum != jsonDigest(owner) || owner.Namespace != oldNamespace {
			return anchor.Unexpected("%s does not check against its folder", path)
		}
		owner.Namespace = newNamespace
		owner.Checksum = jsonDigest(owner)
		encoded, _ := json.Marshal(owner)
		plan.File(AnchorSidecar, path, data, encoded)
	}
	return nil
}

// VerifyRelocatedSidecars reads every provider sidecar folder's owner record again and checks it against its folder, as
// ABCP's next start does before it removes the folder; it removes nothing.
func VerifyRelocatedSidecars(root string) error {
	path := filepath.Join(root, SidecarDirectory)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	directory, err := privateDirectory(path, false)
	if err != nil {
		return fmt.Errorf("open %s: %w", SidecarDirectory, err)
	}
	defer directory.Close()
	namespace, err := runtimeNamespaceID(directory)
	if err != nil {
		return err
	}
	entries, err := directory.ReadDir(maxRuntimeEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "sidecar-") {
			continue
		}
		data, err := anchor.ReadFile(filepath.Join(path, entry.Name(), "owner.json"), 1024)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		var owner runtimeOwner
		if strictjson.Decode(data, &owner) != nil {
			return fmt.Errorf("%w: sidecar %s's owner record does not decode", ErrIntegrity, entry.Name())
		}
		checksum := owner.Checksum
		owner.Checksum = ""
		if owner.Kind != "ActivitySidecarRuntimeV1" || owner.Namespace != namespace || owner.Directory != entry.Name() || checksum != jsonDigest(owner) {
			return fmt.Errorf("%w: sidecar %s's owner record does not name its folder", ErrIntegrity, entry.Name())
		}
	}
	return nil
}

// VerifyRelocatedStore opens the activity store in the service root as ABCP does and loads every run's log through its
// own checks, with each run's registration as the catalog now gives it.
func VerifyRelocatedStore(root string, registrations []runtimecatalog.RunRegistrationV1) (resultErr error) {
	store, err := OpenStore(root + "/activity")
	if err != nil {
		return fmt.Errorf("open the activity store: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, store.Close()) }()
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, registration := range registrations {
		if _, initialized := store.registry.Runs[registration.RunID]; !initialized {
			continue
		}
		if _, err := os.Lstat(store.path(registration.RunID)); errors.Is(err, os.ErrNotExist) {
			continue // a forgotten run keeps its initialization, not its log
		}
		if _, err := store.load(registration.RunID, jsonDigest(registration)); err != nil {
			return fmt.Errorf("load run %s's activity: %w", registration.RunID, err)
		}
	}
	return nil
}
