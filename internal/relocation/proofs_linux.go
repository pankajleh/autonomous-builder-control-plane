//go:build linux

package relocation

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

// translationName is, in relocation/, the manifest relocate-provider-proofs writes of the root as it stands before it
// records its translation (pending.json), and removes once the translation is recorded or undone. A crashed translation
// is checked against it, as a crashed relocate is checked against its manifest.
const translationName = "provider-proofs.json"

func translationPath(root string) string { return filepath.Join(stateDirectory(root), translationName) }

// WriteProofSheet records the provider proofs of a service root where they were written, with its ABCP stopped
// (docs/plans/relocate-provider-proofs.md): exactly what relocate-manifest lists of them, after the same checks of the
// whole root. It writes only opts.Out.
func WriteProofSheet(opts Options) (Summary, error) {
	var summary Summary
	err := survey(opts.ServiceRoot, opts.Out, func(manifest Manifest, out string, surveyed Summary) error {
		sheet := Sheet{Kind: SheetKind, SchemaVersion: 1, CreatedAt: manifest.CreatedAt, ServiceRoot: manifest.ServiceRoot, Root: manifest.Root,
			UID: manifest.UID, BootID: manifest.BootID, Command: opts.Command, ProviderProofs: manifest.ProviderProofs}
		data, err := json.Marshal(sheet)
		if err != nil {
			return err
		}
		data = append(data, '\n')
		if err := writeNewFile(out, data); err != nil {
			return err
		}
		summary = surveyed
		summary.SheetSHA256 = sha256Hex(data)
		return nil
	})
	return summary, err
}

// readSheet reads a sheet only from a protected file of the running user, as readManifest reads a manifest.
func readSheet(path string) (Sheet, []byte, error) {
	absolute, err := filepath.Abs(path)
	if err != nil || path == "" {
		return Sheet{}, nil, refused("--sheet must name a file")
	}
	stat, err := lstat(absolute)
	if err != nil {
		return Sheet{}, nil, refused("the sheet cannot be read: %v", err)
	}
	if stat.Mode&syscall.S_IFMT != syscall.S_IFREG || stat.Mode&0o7777 != 0o600 || int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 {
		return Sheet{}, nil, refused("the sheet must be a 0600 regular file of the running user with one link")
	}
	data, err := anchor.ReadFile(absolute, MaxManifestBytes)
	if err != nil {
		return Sheet{}, nil, refused("the sheet cannot be read: %v", err)
	}
	var sheet Sheet
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&sheet); err != nil || sheet.Kind != SheetKind || sheet.SchemaVersion != 1 || !canonicalAbsolute(sheet.ServiceRoot) {
		return Sheet{}, nil, refused("the sheet is not a %s", SheetKind)
	}
	if err := checkProofEntries(sheet.ProviderProofs); err != nil {
		return Sheet{}, nil, err
	}
	return sheet, data, nil
}

// readTranslation reads relocate-provider-proofs' own manifest of a translation in progress, which must be the one its
// record names and be made with this sheet, for this root on this disk.
func readTranslation(root string, record pending, sheetSHA string, current anchor.Identity) (Manifest, []byte, error) {
	data, err := anchor.ReadFile(translationPath(root), MaxManifestBytes)
	if errors.Is(err, syscall.ENOENT) {
		return Manifest{}, nil, refused("%s is a relocation in progress: run abcp relocate with its manifest to finish it", pendingPath(root))
	}
	if err != nil {
		return Manifest{}, nil, refused("%s cannot be read: %v", translationPath(root), err)
	}
	var manifest Manifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&manifest) != nil || manifest.Kind != TranslationKind || manifest.SchemaVersion != ManifestSchemaVersion ||
		sha256Hex(data) != record.ManifestSHA256 || manifest.ServiceRoot != root || manifest.Root != current ||
		len(manifest.Namespaces) == 0 || manifest.Namespaces[0].Path != root || checkProofEntries(manifest.ProviderProofs) != nil {
		return Manifest{}, nil, refused("%s is not the translation %s records: it was not left by relocate-provider-proofs", translationPath(root), pendingPath(root))
	}
	if manifest.Translation == nil {
		return Manifest{}, nil, refused("%s records no translation: it was not left by relocate-provider-proofs", translationPath(root))
	}
	if manifest.Translation.SheetSHA256 != sheetSHA {
		return Manifest{}, nil, refused("a translation of %s's provider proofs with another sheet (%s) is unfinished: run abcp relocate-provider-proofs with that sheet", root, manifest.Translation.SheetSHA256)
	}
	return manifest, data, nil
}

// RelocateProviderProofs translates the provider proofs of a service root relocated with a manifest that did not list
// them (a version 1 manifest), with the sheet provider-proof-sheet made of the same root where it was moved from: what
// relocate does for them (activity.RelocationPlan), applied to the root as it stands, under relocate's locks, journal,
// gate, check and record (apply). Only the activity logs holding a translated proof and their anchors are rewritten. A
// second run finds nothing to translate (ErrNothingToTranslate) and writes nothing.
func RelocateProviderProofs(opts Options) (Summary, error) {
	root := opts.ServiceRoot
	if err := canonicalRoot(root); err != nil {
		return Summary{}, err
	}
	sheet, sheetData, err := readSheet(opts.Sheet)
	if err != nil {
		return Summary{}, err
	}
	sheetSHA := sha256Hex(sheetData)
	if !digestPattern.MatchString(opts.ExpectSheetSHA256) {
		return Summary{}, refused("--expect-sheet-sha256 must be the sheet's SHA-256 as provider-proof-sheet printed it")
	}
	if opts.ExpectSheetSHA256 != sheetSHA {
		return Summary{}, refused("the sheet's SHA-256 is %s, not %s: it is not the sheet provider-proof-sheet wrote", sheetSHA, opts.ExpectSheetSHA256)
	}
	if sheet.ServiceRoot != root {
		return Summary{}, refused("the sheet is of %s, not %s", sheet.ServiceRoot, root)
	}
	summary := Summary{ServiceRoot: root, SheetSHA256: sheetSHA, OldRoot: sheet.Root, ProviderProofs: len(sheet.ProviderProofs)}
	rootStat, err := lstat(root)
	if err != nil {
		return summary, refused("%v", err)
	}
	current := identityOf(rootStat)
	summary.NewRoot = current
	// One relocate at a time, as relocate holds it. A root never relocated has no relocation/: nothing was moved here.
	relocationLock, err := lockRelocation(root, false)
	if err != nil {
		return summary, err
	}
	if relocationLock == nil {
		return summary, refused("%s holds no relocation ledger: it was not moved here by abcp relocate", root)
	}
	defer relocationLock.Close()
	locks, err := acquireLocks(root)
	if err != nil {
		return summary, err
	}
	defer func() { locks.release() }()
	summary, err = translateOrResume(root, sheet, sheetSHA, current, opts, locks, summary)
	// A translation recorded or undone has no record left; its manifest goes last.
	if present, _, _ := exists(pendingPath(root)); !present {
		if removeErr := removeTranslation(root); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}
	return summary, err
}

func removeTranslation(root string) error {
	if err := os.Remove(translationPath(root)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncDirectory(stateDirectory(root))
}

func translateOrResume(root string, sheet Sheet, sheetSHA string, current anchor.Identity, opts Options, locks *lockSet, summary Summary) (Summary, error) {
	record, found, err := loadPending(root)
	if err != nil {
		return summary, err
	}
	gated, _, err := exists(applyingPath(root))
	if err != nil {
		return summary, refused("%v", err)
	}
	if found {
		manifest, manifestData, err := readTranslation(root, record, sheetSHA, current)
		if err != nil {
			return summary, err
		}
		summary.ManifestSHA256 = record.ManifestSHA256
		var done bool
		summary, done, err = resume(root, manifest, manifestData, record.ManifestSHA256, record, gated, current, opts, locks, summary)
		if done {
			return summary, err
		}
	} else if gated {
		return summary, refused("%s exists with no relocation in progress: it was not left by relocate", applyingPath(root))
	}
	// No translation in progress: a manifest left by one that stopped before its record names nothing.
	if err := removeTranslation(root); err != nil {
		return summary, err
	}
	return translate(root, sheet, sheetSHA, current, opts, locks, summary)
}

// translate checks that the root was moved here from the sheet's root and opens as it stands, plans the activity store
// again with the sheet's provider proofs and rewrites exactly the anchors that plan changes, which must be activity logs
// and their anchors only.
func translate(root string, sheet Sheet, sheetSHA string, current anchor.Identity, opts Options, locks *lockSet, summary Summary) (Summary, error) {
	records, err := History(root)
	if err != nil {
		return summary, err
	}
	var move *RecordV1
	for index := len(records) - 1; index >= 0 && move == nil; index-- {
		if records[index].OldRoot != records[index].NewRoot {
			move = &records[index]
		}
	}
	after, moved := activityHead(move, false)
	if move == nil || move.ServiceRoot != root || move.OldRoot != sheet.Root || move.NewRoot != current {
		return summary, refused("the relocation ledger of %s records no move from the sheet's root (%s) to this disk (%s): the sheet is not of the root this one was moved from", root, sheet.Root, current)
	}
	if sheet.UID != os.Geteuid() {
		return summary, refused("the sheet was made by uid %d, not by the user ABCP runs as here (%d)", sheet.UID, os.Geteuid())
	}
	// The root as it stands: every anchor checks against the objects it names and encodes again byte for byte.
	live := &liveTranslator{recorded: map[string]anchor.Identity{}}
	plan, runs, err := planAll(root, live, nil)
	if err != nil {
		return summary, refused("%v", err)
	}
	for _, change := range plan.Changes {
		content, err := change.Content()
		if err != nil {
			return summary, refused("%s %s%s: %v", change.Kind, change.Path, xattrSuffix(change.Xattr), err)
		}
		if sha256Hex(content) != change.OldSHA256 {
			return summary, refused("%s %s%s does not match its own root: the root does not open as it stands", change.Kind, change.Path, xattrSuffix(change.Xattr))
		}
	}
	ledgers, err := ledgerNamespaces(root, runs)
	if err != nil {
		return summary, err
	}
	namespaces := append([]Namespace{{Kind: NamespaceServiceRoot, Path: root}}, ledgers...)
	scanned, err := scan(namespaces)
	if err != nil {
		return summary, err
	}
	entries, err := topLevel(root)
	if err != nil {
		return summary, err
	}
	summary.Objects, summary.Bytes = len(scanned.objects), scanned.bytes
	// Every object keeps its identity but the rewritten files, whose staged replacements the translator gives once staged.
	translator := &moveTranslator{old: map[string]anchor.Identity{}, new: map[string]anchor.Identity{}, staged: map[string]stagedFile{}}
	for path, index := range scanned.byPath {
		identity := anchor.Identity{Device: scanned.objects[index].Device, Inode: scanned.objects[index].Inode}
		translator.old[path], translator.new[path] = identity, identity
	}
	// ABCP has run on this root since the move: a run forgotten since (its log gone) or whose run folder or repository
	// was removed has no proof the collector can compare, so nothing to translate. Only the runs whose proof's file the
	// collector finds here are translated, each checked as relocate checks it; the others are counted, not refused.
	here, err := activity.ProviderProofFiles(root, byRunID(runs))
	if err != nil {
		return summary, refused("activity: %v", err)
	}
	found := map[string]bool{}
	for _, entry := range here {
		found[entry.RunID] = true
	}
	proofs := []activity.ProviderProofFile{}
	for _, entry := range sheet.ProviderProofs {
		if entry.Holds() {
			summary.Held++
		}
		if !found[entry.RunID] {
			summary.NotHere++
			continue
		}
		proofs = append(proofs, entry)
	}
	discovery, _, err := planAll(root, translator, proofs)
	if err != nil {
		return summary, refused("%v", err)
	}
	keep := map[string]bool{}
	for _, change := range discovery.Changes {
		content, err := change.Content()
		if err != nil {
			return summary, refused("%s %s%s: %v", change.Kind, change.Path, xattrSuffix(change.Xattr), err)
		}
		if sha256Hex(content) == change.OldSHA256 {
			continue
		}
		if change.Kind != activity.AnchorLog && change.Kind != activity.AnchorLogHead {
			return summary, refused("%s %s%s would change, though only provider proofs are translated", change.Kind, change.Path, xattrSuffix(change.Xattr))
		}
		keep[change.Path] = true
		if change.Kind == activity.AnchorLog {
			summary.Translated++
		}
	}
	if len(keep) == 0 {
		return summary, ErrNothingToTranslate
	}
	restricted := restrict(discovery, keep)
	for _, change := range restricted.Changes {
		if change.Kind == activity.AnchorLog && !keep[change.Path+".anchor.json"] {
			return summary, refused("%s would change without its anchor", change.Path)
		}
	}
	// What the record says it translated: the runs whose logs change, and the activity ordinals between the move and now.
	if !moved {
		return summary, refused("the relocation ledger's move of %s records no activity sequence", root)
	}
	through, planned := activityHead(&RecordV1{Heads: discovery.Heads}, true)
	if !planned || through < after {
		return summary, refused("the activity store's sequence (%d) is not after the move's (%d)", through, after)
	}
	translation := &TranslationV1{MoveSequence: move.Sequence, SheetSHA256: sheetSHA, ActivityAfter: after, ActivityThrough: through, Runs: []string{}}
	for _, entry := range proofs {
		if keep[activity.LogPath(root, entry.RunID)] {
			translation.Runs = append(translation.Runs, entry.RunID)
		}
	}
	sort.Strings(translation.Runs)
	if len(translation.Runs) != summary.Translated {
		return summary, refused("%d activity logs would change, but %d of them are the logs of runs the sheet lists", summary.Translated, len(translation.Runs))
	}
	manifest := Manifest{Kind: TranslationKind, SchemaVersion: ManifestSchemaVersion, CreatedAt: now().Format(time.RFC3339Nano), ServiceRoot: root,
		Root: current, UID: os.Geteuid(), BootID: bootID(), Command: opts.Command, Namespaces: namespaces, TopLevel: entries,
		Objects: scanned.objects, ProviderProofs: proofs, Translation: translation}
	if err := recordIdentities(&manifest, live, scanned); err != nil {
		return summary, err
	}
	for _, change := range restricted.Changes {
		manifest.Anchors = append(manifest.Anchors, Anchor{Kind: change.Kind, Path: change.Path, Xattr: change.Xattr, SHA256: change.OldSHA256})
	}
	manifest.Heads = heads(root, discovery, scanned, namespaces)
	data, err := json.Marshal(manifest)
	if err != nil {
		return summary, err
	}
	data = append(data, '\n')
	if _, err := checkStateDirectory(root, true); err != nil {
		return summary, err
	}
	if err := writeNewFile(translationPath(root), data); err != nil {
		return summary, err
	}
	summary.ManifestSHA256 = sha256Hex(data)
	boundaryHook("translation-written")
	return apply(root, manifest, data, summary.ManifestSHA256, opts, locks, summary, translator, restricted, func(t anchor.Translator) (anchor.Plan, error) {
		plan, _, err := planAll(root, t, proofs)
		return restrict(plan, keep), err
	})
}

// activityHead answers the activity store's sequence a record's activity-sequence head holds: its old value (before,
// as a translation, which changes no sequence, plans it) or its new one (as a move leaves it).
func activityHead(record *RecordV1, old bool) (uint64, bool) {
	if record == nil {
		return 0, false
	}
	for _, head := range record.Heads {
		if head.Name != activity.AnchorSequence {
			continue
		}
		value := head.New
		if old {
			value = head.Old
		}
		number, _, found := strings.Cut(value, ":")
		sequence, err := strconv.ParseUint(number, 10, 64)
		if !found || err != nil || strconv.FormatUint(sequence, 10) != number {
			return 0, false
		}
		return sequence, true
	}
	return 0, false
}

// ProofTranslation is one relocate-provider-proofs record of a service root's relocation ledger, checked.
type ProofTranslation struct {
	Sequence int
	TranslationV1
}

// ProviderProofTranslations answers every translation of provider proofs a service root's relocation ledger records,
// read as relocate reads the ledger (History: every record's chain and the head checked). Each is checked against the
// ledger itself: a record of this root that moved nothing, naming as its move an earlier record that did, with no move
// in between, the two records' activity-sequence heads its activity ordinals, and one log and one log anchor rewritten
// for each run it names. A root never relocated answers none. Any read or check error is answered as such, and a
// reader then accepts nothing by a translation.
func ProviderProofTranslations(root string) ([]ProofTranslation, error) {
	records, err := History(root)
	if err != nil {
		return nil, err
	}
	var result []ProofTranslation
	for index, record := range records {
		if record.Translation == nil {
			continue
		}
		t := *record.Translation
		if record.ServiceRoot != root || record.OldRoot != record.NewRoot || t.MoveSequence < 1 || t.MoveSequence > index {
			return nil, refused("the relocation ledger's record %d is not a translation of a move before it", record.Sequence)
		}
		move := records[t.MoveSequence-1]
		if move.Translation != nil || move.OldRoot == move.NewRoot || move.NewRoot != record.OldRoot || move.ServiceRoot != record.ServiceRoot {
			return nil, refused("the relocation ledger's record %d names as its move record %d, which is not the move of this root", record.Sequence, t.MoveSequence)
		}
		for _, between := range records[t.MoveSequence:index] {
			if between.OldRoot != between.NewRoot {
				return nil, refused("the relocation ledger's record %d follows another move than its own", record.Sequence)
			}
		}
		after, movedOK := activityHead(&move, false)
		through, plannedOK := activityHead(&record, true)
		if !movedOK || !plannedOK || after != t.ActivityAfter || through != t.ActivityThrough || through < after || !digestPattern.MatchString(t.SheetSHA256) {
			return nil, refused("the relocation ledger's record %d does not hold the activity sequences of its move and its own", record.Sequence)
		}
		if len(t.Runs) == 0 || 2*len(t.Runs) != record.Files || record.Xattrs != 0 {
			return nil, refused("the relocation ledger's record %d names %d runs for %d files", record.Sequence, len(t.Runs), record.Files)
		}
		for position, run := range t.Runs {
			if runtimecatalog.ValidateIdentifier(run) != nil || position > 0 && t.Runs[position-1] >= run {
				return nil, refused("the relocation ledger's record %d names runs that are not sorted run identifiers", record.Sequence)
			}
		}
		result = append(result, ProofTranslation{Sequence: record.Sequence, TranslationV1: t})
	}
	return result, nil
}

// TranslatedRuns answers whether a run's provider proofs were translated, from the root's relocation ledger, for the
// collector (activity.Service.SetTranslatedRuns). When the ledger does not read or check, every run counts as
// translated, so every provider-integrity failure is recorded as a marker of its own, which nothing accepts.
func TranslatedRuns(root string) (func(run string) bool, error) {
	translations, err := ProviderProofTranslations(root)
	if err != nil {
		return func(string) bool { return true }, err
	}
	runs := map[string]bool{}
	for _, translation := range translations {
		for _, run := range translation.Runs {
			runs[run] = true
		}
	}
	return func(run string) bool { return runs[run] }, nil
}

// restrict answers the changes of plan to the files keep names, in plan's order, and all its heads.
func restrict(plan anchor.Plan, keep map[string]bool) anchor.Plan {
	result := anchor.Plan{Heads: plan.Heads}
	for _, change := range plan.Changes {
		if change.Xattr == "" && keep[change.Path] {
			result.Changes = append(result.Changes, change)
		}
	}
	return result
}
