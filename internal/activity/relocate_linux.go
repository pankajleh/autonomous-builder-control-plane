//go:build linux

package activity

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
//
// proofs are the provider proofs' progress files relocate-manifest recorded (ProviderProofFiles): each listed run's
// proofs are checked against its entry and the progress file here, and written naming that file (translateProofs). A
// run's proofs that no entry lists are written as they are.
func RelocationPlan(root string, runs map[string]runtimecatalog.RelocatedRun, t anchor.Translator, proofs []ProviderProofFile) (anchor.Plan, error) {
	var plan anchor.Plan
	listed := make(map[string]ProviderProofFile, len(proofs))
	for _, entry := range proofs {
		if _, duplicate := listed[entry.RunID]; duplicate {
			return plan, anchor.Unexpected("run %s's provider proof is listed twice", entry.RunID)
		}
		listed[entry.RunID] = entry
	}
	store := root + "/activity"
	witnessPath := store + ".namespace.json"
	_, storeErr := os.Lstat(store)
	_, witnessErr := os.Lstat(witnessPath)
	switch {
	case errors.Is(storeErr, os.ErrNotExist) && errors.Is(witnessErr, os.ErrNotExist):
	case storeErr != nil || witnessErr != nil:
		return plan, anchor.Unexpected("the activity store and its namespace witness are not both present")
	default:
		if err := storePlan(&plan, root, store, witnessPath, runs, t, listed); err != nil {
			return plan, err
		}
	}
	for run := range listed {
		return plan, anchor.Unexpected("run %s's provider proof is listed, but the activity store holds no log of it", run)
	}
	if err := sidecarPlan(&plan, filepath.Join(root, SidecarDirectory), t); err != nil {
		return plan, err
	}
	return plan, nil
}

// storePlan plans the store's anchors; it removes from listed each entry whose run's log it planned.
func storePlan(plan *anchor.Plan, root, store, witnessPath string, runs map[string]runtimecatalog.RelocatedRun, t anchor.Translator, listed map[string]ProviderProofFile) error {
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
		var entry *ProviderProofFile
		if listedEntry, found := listed[run]; found {
			entry = &listedEntry
			delete(listed, run)
		}
		if err := logPlan(plan, root, filepath.Join(store, name), run, registry.Runs[run].Generation, runs[run], t, entry); err != nil {
			return err
		}
	}
	return nil
}

func logPlan(plan *anchor.Plan, root, path, run, generation string, relocated runtimecatalog.RelocatedRun, t anchor.Translator, entry *ProviderProofFile) error {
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
	var translation *proofTranslation
	if entry != nil {
		proofs, err := logProofs(path, data)
		if err != nil {
			return err
		}
		if translation, err = translateProofs(root, run, relocated.New, proofs, *entry); err != nil {
			return err
		}
	}
	_, anchoredTail, err := rechainLog(path, data, run, generation, relocated, head, translation)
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
		next, _, err := rechainLog(path, data, run, generation, relocated, head, translation)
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
// with the relocated registration in its header, each provider proof naming translation.from naming translation.to
// instead (none with no translation), and its checksum chain computed again, and the new chain head at the anchor's
// length. A proof's file identity is a 64-digit digest either way, so the log keeps its length.
func rechainLog(path string, data []byte, run, generation string, relocated runtimecatalog.RelocatedRun, head logAnchor, translation *proofTranslation) ([]byte, string, error) {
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
		if translation != nil && record.Provider != nil && record.Provider.FileIdentity == translation.from {
			record.Provider.FileIdentity = translation.to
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
// own checks, with each run's registration as the catalog now gives it. For each run whose entry in proofs held where it
// was recorded, the run's provider proof (the one the collector compares) must name its progress file here, as the
// collector finds it, and that file must begin with what the proof recorded.
func VerifyRelocatedStore(root string, registrations []runtimecatalog.RunRegistrationV1, proofs []ProviderProofFile) (resultErr error) {
	holding := map[string]ProviderProofFile{}
	for _, entry := range proofs {
		if entry.Holds() {
			holding[entry.RunID] = entry
		}
	}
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
		log, err := store.load(registration.RunID, jsonDigest(registration))
		if err != nil {
			return fmt.Errorf("load run %s's activity: %w", registration.RunID, err)
		}
		entry, listed := holding[registration.RunID]
		if !listed {
			continue
		}
		delete(holding, registration.RunID)
		if err := verifyProof(root, registration, entry, log.provider); err != nil {
			return err
		}
	}
	for run := range holding {
		return fmt.Errorf("%w: run %s's provider proof is listed, but its activity log is not here", ErrIntegrity, run)
	}
	return nil
}

// verifyProof checks a run's provider proof against its progress file here as the collector's next batch does
// (progressProof): the same file, by the same rules, with the proof's identity, at least the proof's size and its prefix.
func verifyProof(root string, registration runtimecatalog.RunRegistrationV1, entry ProviderProofFile, proof *providerProof) error {
	run := registration.RunID
	if proof == nil {
		return fmt.Errorf("%w: run %s's activity holds no provider proof", ErrIntegrity, run)
	}
	path, file, info, err := proofFile(root, registration, *proof)
	if err != nil {
		return fmt.Errorf("%w: run %s's provider proof: %v", ErrIntegrity, run, err)
	}
	defer file.Close()
	held, read := prefixDigest(file, entry.Size)
	if path != entry.Path || generationFileID(file) != proof.FileIdentity || info.Size() < proof.Size || info.Size() < entry.Size ||
		!read || held != entry.SHA256 || !prefixesHold(file, info.Size(), []providerProof{*proof}) {
		return fmt.Errorf("%w: run %s's provider proof does not hold for its progress file %s", ErrIntegrity, run, path)
	}
	return nil
}

// prefixDigest answers the SHA-256 of f's first size bytes, read from its start; f is left at its start.
func prefixDigest(f *os.File, size int64) (string, bool) {
	if _, err := f.Seek(0, io.SeekStart); err != nil || size < 0 {
		return "", false
	}
	hash := sha256.New()
	if _, err := io.CopyN(hash, f, size); err != nil {
		return "", false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", false
	}
	return hex.EncodeToString(hash.Sum(nil)), true
}

// relocationCatalog gives the collector's binding resolution (Resolver) a run's registration as relocate read it from the
// catalog, which relocate holds locked.
type relocationCatalog map[string]runtimecatalog.RunRegistrationV1

func (c relocationCatalog) ReadRun(run string) (runtimecatalog.RunRegistrationV1, error) {
	registration, found := c[run]
	if !found {
		return runtimecatalog.RunRegistrationV1{}, ErrIntegrity
	}
	return registration, nil
}

// logProofs answers the provider proofs in a run's activity log, in the order they were written. The last is the one the
// collector compares with (Store.proof).
func logProofs(path string, data []byte) ([]providerProof, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), 32<<10)
	if !scanner.Scan() {
		return nil, anchor.Unexpected("%s has no header", path)
	}
	var proofs []providerProof
	for scanner.Scan() {
		var record logRecord
		if strictjson.Decode(scanner.Bytes(), &record) != nil {
			return nil, anchor.Unexpected("%s holds a record that does not decode", path)
		}
		if record.Provider != nil {
			proofs = append(proofs, *record.Provider)
		}
	}
	if scanner.Err() != nil {
		return nil, anchor.Unexpected("%s cannot be read whole", path)
	}
	return proofs, nil
}

// ofFile answers the proofs that name the file identity file.
func ofFile(proofs []providerProof, file string) []providerProof {
	var result []providerProof
	for _, p := range proofs {
		if p.FileIdentity == file {
			result = append(result, p)
		}
	}
	return result
}

// proofFile finds the progress file the collector compares proof with, by the collector's own rules: the run's binding
// (Resolver.ResolveBinding: its registration, admission binding, manifest, plan, repository and walled run folder; no
// live worktree, which a run paused or finished may have given back), then the one file of
// <worktree repository>/.ralphex/progress whose session is the proof's (progressFile), opened as progressProof opens it.
// It answers the file open, with its path and its size, or why it is not there.
func proofFile(root string, registration runtimecatalog.RunRegistrationV1, proof providerProof) (string, *os.File, os.FileInfo, error) {
	run := registration.RunID
	scope, err := Resolver{Root: root, Catalog: relocationCatalog{run: registration}}.ResolveBinding(context.Background(), run)
	if err != nil {
		return "", nil, nil, fmt.Errorf("its binding does not resolve: %v", err)
	}
	if scope.ExactEdit {
		return "", nil, nil, errors.New("an exact edit has no provider detail")
	}
	folder := filepath.Join(scope.worktreeRepository(), ".ralphex", "progress")
	path, err := progressFile(scope, func(id string) bool { return sourceID(id) == proof.Session })
	if err != nil {
		return "", nil, nil, fmt.Errorf("%s holds no single progress file of its session", folder)
	}
	file, err := openRegular(path, os.O_RDONLY, false)
	if err != nil {
		return path, nil, nil, fmt.Errorf("%s cannot be opened as the collector opens it: %v", path, err)
	}
	info, err := file.Stat()
	if err != nil || info.Size() > MaxBytes {
		file.Close()
		return path, nil, nil, fmt.Errorf("%s is over %d bytes or cannot be read", path, MaxBytes)
	}
	return path, file, info, nil
}

// ProviderProofFiles answers, for every run of runs (the catalog's, by run ID) whose activity log holds a provider proof,
// the progress file its last proof names as the collector finds it, for relocate-manifest to record
// (docs/plans/relocate-provider-proofs.md): the file's path, identity and size there, and whether it begins with what
// each of the run's proofs of it recorded. The store and its logs are checked first (RelocationPlan).
//
// A run whose binding no longer resolves, whose progress folder or file is gone (a removed run folder or repository),
// whose folder holds more than one file of the proof's session, or whose file has no identity on this filesystem gets no
// entry. relocate then copies its proofs as they are, still naming the old disk's file, and nothing changes for it: the
// collector compares a proof only when it reads the run's provider detail, which needs that binding and that file, so it
// never compares this one; if the file came back, the proof would fail closed (a provider-integrity marker) here as it
// would have there.
func ProviderProofFiles(root string, runs map[string]runtimecatalog.RelocatedRun) ([]ProviderProofFile, error) {
	names := make([]string, 0, len(runs))
	for run := range runs {
		names = append(names, run)
	}
	sort.Strings(names)
	var result []ProviderProofFile
	for _, run := range names {
		path := LogPath(root, run)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue // no activity, or a forgotten run's
		}
		data, err := anchor.ReadFile(path, MaxBytes)
		if err != nil {
			return nil, err
		}
		proofs, err := logProofs(path, data)
		if err != nil {
			return nil, err
		}
		if len(proofs) == 0 {
			continue
		}
		last := proofs[len(proofs)-1]
		progress, file, info, err := proofFile(root, runs[run].Old, last)
		if err != nil {
			continue // no entry: see above
		}
		identity := generationFileID(file)
		whole, read := prefixDigest(file, info.Size())
		if identity == "" || !read {
			file.Close()
			continue
		}
		result = append(result, ProviderProofFile{RunID: run, Path: progress, ProofFileIdentity: last.FileIdentity, FileIdentity: identity,
			Size: info.Size(), SHA256: whole, PrefixMatches: prefixesHold(file, info.Size(), ofFile(proofs, last.FileIdentity))})
		file.Close()
	}
	return result, nil
}

// proofTranslation is how relocate writes one run's provider proofs: each naming from names to.
type proofTranslation struct{ from, to string }

// translateProofs checks a run's provider proofs against its entry and its progress file here, found as the collector
// finds it with the run's relocated registration, and answers how they are written here; nil writes them as they are.
//
//   - A proof that did not hold where it was recorded (ProviderProofFile.Holds) is written as it is: it failed there and
//     fails the same way here. It must still be the proof the entry recorded.
//   - A proof that held must name the entry's file (or, when relocate-provider-proofs runs again, already the one here);
//     the file must be here at the same path, hold at least what it held there and begin with what each proof of it
//     recorded. Then every proof of that file names the file here.
//
// Any other state is refused, naming the run and why: relocate writes nothing.
func translateProofs(root, run string, registration runtimecatalog.RunRegistrationV1, proofs []providerProof, entry ProviderProofFile) (*proofTranslation, error) {
	if len(proofs) == 0 {
		return nil, anchor.Unexpected("run %s's provider proof is listed, but its activity log holds none", run)
	}
	last := proofs[len(proofs)-1]
	if !entry.Holds() {
		if last.FileIdentity != entry.ProofFileIdentity {
			return nil, anchor.Unexpected("run %s's provider proof is not the one recorded where the manifest was made", run)
		}
		return nil, nil
	}
	path, file, info, err := proofFile(root, registration, last)
	if err != nil {
		return nil, anchor.Unexpected("run %s's progress file %s is not here as the collector finds it (%v): copy the run's folder with the root", run, entry.Path, err)
	}
	defer file.Close()
	if path != entry.Path {
		return nil, anchor.Unexpected("run %s's provider proof names %s here, not %s as where the manifest was made", run, path, entry.Path)
	}
	here := generationFileID(file)
	if here == "" {
		return nil, anchor.Unexpected("run %s's progress file %s has no birth time or inode generation on this filesystem", run, path)
	}
	from := entry.ProofFileIdentity
	switch last.FileIdentity {
	case entry.ProofFileIdentity:
	case here:
		from = here // translated already
	default:
		return nil, anchor.Unexpected("run %s's provider proof names neither its progress file where the manifest was made nor %s here", run, path)
	}
	if info.Size() < entry.Size {
		return nil, anchor.Unexpected("run %s's progress file %s holds %d bytes here, fewer than the %d where the manifest was made", run, path, info.Size(), entry.Size)
	}
	if held, read := prefixDigest(file, entry.Size); !read || held != entry.SHA256 {
		return nil, anchor.Unexpected("run %s's progress file %s does not begin here with the %d bytes it held where the manifest was made", run, path, entry.Size)
	}
	if !prefixesHold(file, info.Size(), ofFile(proofs, from)) {
		return nil, anchor.Unexpected("run %s's progress file %s does not begin here with what its provider proofs recorded: it changed after the manifest was made", run, path)
	}
	return &proofTranslation{from: from, to: here}, nil
}
