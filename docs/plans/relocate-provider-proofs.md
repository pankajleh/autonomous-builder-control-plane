# Moving a root moves its provider proofs too: `relocate-manifest` lists them, `relocate` translates them, and a one-off for a root already moved

Status: **built**, 2026-11-29, not deployed. Exact base: `f21f552` (#213); §4 (the markers the move left) stacks on
#214. Follows `docs/plans/relocate-service-root.md`
(#212), whose "What a move still changes" named this gap for a build interrupted by a move.

## Why

The service root was moved to the new host with `abcp relocate-manifest`, `rsync -aHX --delete` of every folder at the
same paths, and `abcp relocate` (exit 0). `relocate` checks and rewrites every identity anchor of the root and its
ledgers, but not the activity collector's **provider proofs**:

- Each run's activity log (`activity/<sha256(run)>.jsonl`) holds `{"provider": …}` records: the Ralphex progress file's
  session digest, generation, **file identity**, size and the SHA-256 of its first `size` bytes. Each provider batch
  compares the run's last proof with the file (`progressProof`); a different file identity is `ErrIntegrity`.
- The file identity is `generationFileID`: device, inode, birth time and inode generation (statx and
  `FS_IOC_GETVERSION`). Any copy gives the file a new one.
- The file is `<worktree repository>/.ralphex/progress/<the file of the session>`, in the run's product repository or
  walled run folder, outside the service root: in neither the manifest's objects nor its identities (on the live
  manifest, 0 of 10,024 objects and 6,528 identities).
- `rechainLog` rewrote each log's registration and checksums and left the proofs as they were.

On the new host, 7 runs paused for a person, worktrees on disk, log `abcp activity marker … marker=provider-integrity
step=progress-before class=integrity` about every 5 minutes. Each has a provider-integrity marker in its activity, so
the preview and hosted resolvers refuse it. A resumed run's new progress would be refused too.

## 1. `relocate-manifest` lists every proof's progress file

Manifest **schema version 2** adds `provider_proofs`. For every run whose activity log holds a provider proof,
`activity.ProviderProofFiles` finds the file its last proof names **by the collector's own rules**. First the run's
binding (`Resolver.ResolveBinding`: its registration, admission binding, manifest, plan, repository and walled run
folder, with no live worktree, which a paused or finished run may have given back). Then the one file of
`<worktree repository>/.ralphex/progress` whose session is the proof's (`progressFile`, which `progressProof` now
shares), opened as `progressProof` opens it. The entry, `activity.ProviderProofFile`:

| Field | What |
|---|---|
| `run_id`, `path` | the run and the progress file |
| `proof_file_identity` | the identity the run's last proof records |
| `file_identity`, `size`, `sha256` | the file's own identity there, its size, and the SHA-256 of those `size` bytes (the bytes after the last proof included, which no proof covers) |
| `prefix_matches` | whether the file begins with what each proof of it recorded (first `size` bytes, SHA-256) |

A proof **held** where it was recorded when `file_identity` equals `proof_file_identity` and `prefix_matches` is true.

A run gets **no entry** when its binding no longer resolves, its progress folder or file is gone (a removed run folder
or repository), its folder holds more than one file of the session, or the file has no identity on that filesystem.
Its proofs then come across as they are and nothing changes for it. The collector compares a proof only when it reads
the run's provider detail, which needs that binding and that file, so it never compares this one. If the file came
back, the proof would fail closed (a provider-integrity marker) on the new host as it would have on the old one.

`relocate-manifest` plans the root again with its entries and requires every anchor to come out byte for byte (on the
disk it was made on every proof already names its file), so `relocate`'s own check of each entry passes there first.

A **version 1** manifest is refused: relocating with it would leave every proof naming the old disk's file.

## 2. `relocate` translates them, inside the same plan

`activity.RelocationPlan` takes the manifest's entries. For each entry, before the run's log is re-chained
(`translateProofs`):

- **The proof held there.** Its last proof must name the entry's file (`proof_file_identity`). The file must be here,
  found by the same rules with the run's relocated registration, at the same path. It must hold at least the entry's
  `size`, its first `size` bytes must hash to the entry's `sha256`, and its first bytes must hash as each proof of it
  recorded (content unchanged, the sheet's size and digest checked rather than trusted). Then every proof of that file
  is written with the file's identity here, and the log is re-chained as before: the identity is a 64-digit digest
  either way, so the log keeps its length. A last proof that already names the file here counts as translated: only
  the one-off below meets that.
- **The proof did not hold there.** It failed on the old host and is written as it is, so it fails the same way here.
  It must still be the proof the entry recorded.
- **Anything else is refused** with `anchor.Unexpected`, naming the run and why: a mismatching identity, a changed or
  shorter file, a file not copied ("copy the run's folder with the root"), an entry for a run with no log. `relocate`
  writes nothing then.

The rewritten log is the same `activity-log` change as before, so it is journalled in `pending.json`, staged, swapped
behind the gate and recorded like every anchor. The check of the moved root (`verify`) then checks each proof that held,
with the store's own load: it must name its progress file here, be no larger than the file, and match the file's
prefix and the entry's `size` bytes, as the collector's next batch does. A failure undoes the move.

## 3. A root already moved without (1)–(2): `provider-proof-sheet` and `relocate-provider-proofs`

**`abcp provider-proof-sheet --service-root <root> --out <file>`**, on the old root with its ABCP stopped, runs exactly
the checks of `relocate-manifest` (the same `survey`: locks, the whole root checked, the entries found and checked). It
writes only `--out` (`0600`, which must not exist and must be outside every namespace), a `ServiceRootProviderProofSheetV1`
holding the root's path, device and inode, uid and boot id, and exactly the `provider_proofs` a manifest lists. It
prints `provider_proofs=<n> sheet_sha256=<digest>`.

A separate command rather than a flag on `relocate-manifest`: its output has its own kind and is read by its own
command, and one command keeps writing one kind of file.

**`abcp relocate-provider-proofs --service-root <root> --sheet <file> --expect-sheet-sha256 <digest>`**, on the new
root, applies (2) to the root as it stands:

1. The sheet is a `0600` file of the running user, the one the printed digest names, of this root's path.
2. It takes `relocation/.lock` and ABCP's own locks without waiting, and refuses a live run owner, as `relocate` does:
   **it refuses while ABCP runs.** A root with no `relocation/` was not moved here and is refused.
3. A translation it left unfinished is finished, or its stage discarded, from its own record, as `relocate` finishes
   its own (`resume`). An unfinished `relocate` is refused ("run abcp relocate with its manifest").
4. The relocation ledger's last move must be from the sheet's root (device and inode) to this disk, at this path.
5. The root must open as it stands: every anchor checks against its objects and encodes again byte for byte.
6. ABCP ran on this root after the move, so a run forgotten since (its log gone) or whose progress file is gone has no
   proof the collector can compare: it is counted (`not_here`), not refused. The rest are planned as in (2). Only the
   changed anchors are kept, and they must be activity logs and their anchors only. None: exit 3, nothing written.
7. It writes its own manifest of the root as it stands, `relocation/provider-proofs.json` (kind
   `ServiceRootProviderProofTranslationV1`, its objects, the kept anchors, the entries, the sheet's digest). Then it
   runs `relocate`'s own steps (`apply`): `pending.json`, stage, gate, swap, the check of (2) behind the gate, the
   record in `relocation/history.jsonl` (`OldRoot` = `NewRoot`, command `relocate-provider-proofs`, its manifest kept as
   `<seq>.manifest.json`), clean-up. A crash at any step is finished by running it again. Its manifest goes last.
8. **A second run changes nothing:** every proof already names its file here (exit 3).

It prints `listed held translated not_here files record`. Exit 0 translated, 3 nothing to translate, 1 refused or
undone, 2 usage.

**`abcp serve`, and `abcp run --service-root` before it writes anything, refuse a root with a relocation or a
translation unfinished** (`relocation.Unfinished`: a `relocation/pending.json`, at any state), saying to run the same
command again. A relocation folder that cannot be read is refused too, with the read error itself. Until the gate is raised (states
`staging` and `prepared`), nothing else keeps ABCP out. An activity event ABCP then records changes what the record was
planned against, so no later run could finish it, and `relocate-manifest` would refuse the root too (Stream B's probe:
a crash at `prepared`, one activity event, then every run refused). A root with no `relocation/`, or one whose moves and
translations all finished (no `pending.json`), starts as before. **If `relocate-provider-proofs` (or `relocate`) exits
abnormally, killed or with no `abcp …` summary line, run it again with the same arguments before starting ABCP.**

## 4. The markers the move left: accepted only between the move and the translation

Each of the 7 runs has one provider-integrity marker (`activity.ProviderIntegrityID`), recorded after the move. The
preview and hosted resolvers refused the run for it, and a marker review (`marker-reviews/<run>.json`) accepts only step
`revalidate-binding/registration`. Stream B's decision (option 1, bounded): the resolver (`relocatedMarker`, beside
`reviewedMarker` in `internal/preview/resolver.go`) accepts that marker only when all three hold. Each is read from the
relocation ledger as relocate reads it (`relocation.ProviderProofTranslations`: `History`, every record's chain and the
head checked), and any read or check error refuses:

1. **The marker is the collector's failed check, exactly:** the run's provider-integrity identity, title, kind,
   category and status, the provider-integrity key's source digest, and no source IDs. A marker does not hold the step
   (only the collector's diagnostic line does: `abcp activity marker … step=progress-before class=integrity`). The step
   is taken from the translation instead: until it, the run's proof named the old disk's file, which no batch's
   progress-before check can pass here.
2. **The run's proofs were rewritten** by a `relocate-provider-proofs` record, which now carries `translation`:
   `move_sequence`, `sheet_sha256`, `activity_after`, `activity_through` and `runs`. `runs` lists the runs whose logs it
   rewrote, and so no run that was `not_here` and no proof that came across as it was. The reader checks the record
   against the ledger: it is of this root and moved nothing; its move is an earlier record that did, with no other
   move between; its ordinals are the two records' `activity-sequence` heads; and it rewrote one log and one anchor per
   run.
3. **The marker was recorded between the move and the translation:** its ordinal is above `activity_after` (the
   activity sequence the move recorded) and at most `activity_through` (the sequence when the translation was planned,
   with ABCP stopped). Ordinals come from the activity store's own sequence, so no clock is compared.

**A later failure is a marker of its own.** Markers are kept once per identity, so without a change a failure after the
translation would be folded into the accepted marker and never seen. Two pieces stop that:

- `abcp serve` reads the ledger once at its start (`relocation.TranslatedRuns`; no ABCP runs while the ledger changes)
  and gives it to the collector (`activity.Service.SetTranslatedRuns`).
- A provider-integrity failure of a translated run is then recorded as `ProviderIntegrityAfterTranslationID`, which the
  resolver never accepts. A ledger that does not read or check counts every run as translated, so every such failure
  is a marker nothing accepts.

Everything else stays refused as before: any other marker, a marker before the move or after the translation, a run no
translation names.

**A marker review may name either marker**, under the same rule as before (the run, the marker, its ordinal, step
`revalidate-binding/registration` and a reason):
- the run's first marker as `provider-integrity`;
- the later one as `provider-integrity-after-translation`, the name the collector's diagnostic line now gives it.

Without that, a translated run that later hit the failure reviews exist for could never be reviewed. Nor could any run
once the ledger did not check, since every run's failures then go to the later marker (Stream B's second review).

Not covered: projection revisions and cursors still change once at a move, as #212 says.

## Other identities pinned outside the anchors

Searched for `generationFileID`, `physicalID`, `Identity{`, `Stat_t`, `.Ino`, `.Dev`, `statx`, `SameFile`, every
`user.abcp.*` attribute and every JSON field holding a device, inode or file identity:

- **activity:** five pins. The namespace witness (`namespace.go`), the initialization registry's namespace
  (`store.go`, `registry.go`), each log anchor's `Physical` (`store.go`) and each sidecar owner record's namespace
  (`runtime.go`) are rewritten by `storePlan`, `logPlan` and `sidecarPlan` (`relocatedGeneration`, `physicalIDOf`).
  Provider proofs (`provider.go`) are this change.
- **runtimecatalog, actioncontrol (journal and resource guard), ledger (run-transition):** every persisted device and
  inode, in files and `user.abcp.*` attributes, is in `relocate`'s plan (the table in #212's plan).
- **Checked only within one process, never stored:** cilifecycle, evidence, prlifecycle, mergelifecycle, runadmission,
  serviceapi's protected files, workflowauthoritypg, preview's files, eviction (owner only). Each opens, `fstat`s and
  compares in the same process, so a move does not affect it.
- **Derived and handed out:** read-model projection revisions and timeline cursors (the ledger's device and inode),
  computed at each read. They change once at a move, as #212 says. The action journal keeps a request's expected
  revision, but compares it only with the same request again, never with a live revision.

No other stored pin is outside what `relocate` translates.

## Tests

- `internal/activity`: a bound run with two proofs of a growing progress file. The proof is listed (identity, size,
  prefix). Planned with its entry where it was made, every anchor comes out byte for byte. Once the file is copied,
  the old proof fails `progressProof` and the check. Translated, every proof names the copy, the log keeps its length,
  the store opens it, `progressProof` passes against the copy, and a second translation changes nothing. Refused,
  naming the run and writing nothing: a mismatching identity, a proof that did not hold recorded for another file, a
  changed prefix, a shorter copy, a missing file, an entry with no log, and bytes after the last proof changed at the
  same length (Stream B's probe of #214). A run whose progress file is gone gets no
  entry, and a proof that did not hold is written as it is.
- `internal/relocation` (the fixture now binds both runs in a product repository moved with the runtime folder, and
  gives the first a progress file and two proofs): the manifest lists the proof and no object of it. `relocate`
  translates it, the moved root checks, the second run's log holds no proof, and the moved root's own manifest is
  accepted. Refused with the runtime folder unchanged object for object: a mismatching identity, a changed prefix, a
  shorter copy, a progress file not copied, bytes after the last proof changed at the same length, a version 1
  manifest. A proof whose file is gone is not listed and comes
  across as it was. The sheet lists exactly what the manifest lists. The one-off on a root relocated without proofs:
  it translates, only the log and its anchor change, the record is the second, its manifest is kept, nothing is left,
  the root's own manifest is accepted, and a second run changes nothing (exit 3). It refuses another digest, no
  digest, an edited sheet with its own digest, an unprotected sheet, a running ABCP, a file changed since, and a root
  never relocated, each with nothing changed, and a tail after the last proof changed at the same length. A run whose file is gone since the move is counted, not refused. A crash
  at each of 11 steps, from its manifest written to the gate removed, is finished by the next run, recorded once.
  Every existing relocation test (14 crash steps included) now runs with a proof in the root.
- `cmd/abcp`: `provider-proof-sheet` and `relocate-provider-proofs` exit codes (0, 1, 2, 3), the last after a real move.
- The serve guard:
  - A translation, and a relocation, stopped at `staging-recorded` or `prepared` is refused (`relocation.Unfinished`)
    until the same command, run again, finishes it; then it is not refused.
  - `abcp serve` refuses a root holding `relocation/pending.json` with the message to run the same command again.
  - `abcp run --service-root` refuses it too, before its ledger exists.
  - A relocation folder that cannot be read is refused by both with the read error itself, not as an unfinished move.
  - Serve opens the root's catalog as before on a root never relocated and on one relocated and translated to the end;
    run goes on to its manifest as before.
- §4, `internal/preview`: the marker is accepted between the move and the translation, at the translation's last
  ordinal, and as reviewed (as before). It is refused after the translation, before the move, for a run the translation
  does not name, as a later failure's marker of its own, with another source or title, unreviewed on a root never
  relocated, and with a ledger whose head or chain is broken, that has no history, whose folder others can read, whose
  ordinals are not its records' heads, that names no move, that is of another root, or whose files are not its runs'.
  `internal/relocation`, with a real one-off: its record names the translated run, and a marker recorded after the move
  falls inside its ordinals while one recorded after it does not. A run whose file is gone since the move, or whose
  proof came across as it was, is not named. A ledger that does not check makes every run translated, and a root never
  relocated has none. `internal/activity`: a translated run's later failure is a second marker, and another run's is
  folded into its one marker as before. Reviews: the later marker reviewed with the allowed step is accepted, also with
  a ledger that does not check. Refused: another step, the later marker reviewed as the first, the first reviewed as the
  later, an unreviewed later marker (with either ledger) and another ordinal. The existing review tests are unchanged.
- The relocation fixture writes its provider proofs with `internal/activity/activitytest`, which only tests import: the
  `abcp` binary holds no provider-proof writer but the collector's. Activity exports only what reads: a log's path, a
  progress file's session digest and its identity.

## Running it on the new host (each step after the owner's word)

The old host stays stopped and intact; its root is exactly what was copied. `R=/home/devagent/local-integration/repo-c-abcp/runtime`.

1. **Merge both** #214 and the stacked marker change (#215), then build the merged SHA's `abcp`, as the deploy's build
   step does.
2. **On the VPS (the old host)**, with ABCP stopped and the merged build:
   `abcp provider-proof-sheet --service-root $R/service --out ~/provider-proof-sheet.json`. Note the printed
   `sheet_sha256` and `provider_proofs` (at least the 7). Copy the sheet to the AWS host, outside `$R`, keeping it
   `0600`, and carry the digest separately.
3. **On the AWS host (the new one), in one stop**, with the same merged binary throughout:
   1. Stop ABCP as at a restart, with no build running.
   2. Run `abcp relocate-provider-proofs --service-root $R/service --sheet ~/provider-proof-sheet.json --expect-sheet-sha256 <digest>`.
      It must exit 0 with `translated` equal to the number of runs whose proofs held and are still here. Exit 3 means
      there was nothing to translate. Exit 1 leaves the root as it was. If it exits abnormally (killed, or with no
      summary line), run it again before anything else; `abcp serve` refuses the root until it has finished.
   3. Start `abcp serve` with the same merged binary. This is the ABCP restart.
4. Check that the 7 runs log no new `marker=provider-integrity step=progress-before` line, and that a preview of a
   checkpoint of one of them is created.
