# Moving a service root to another disk: `abcp relocate-manifest` and `abcp relocate`

Status: **built**, 2026-11-29, not deployed. Exact base: `0f5435a` (#211). Repo C's design note `AWS_MOVE.md` and
`docs/operator/AWS_MOVE_STREAM_A_A2_A3.md` §4 (Deployflix moves from the VPS to an AWS host).

## Why

In the AWS move's first rehearsal the service root was copied to the new host with rsync and `abcp serve` refused it:
`open service runtime catalog safely`. That is by design. ABCP's integrity anchors record the device and inode of the
directories and files they protect, and every open checks them, so that a namespace replaced behind ABCP's back is never
trusted. A copy gives every object a new device and inode, so every anchor fails. There was no command to move a root.

## The anchors a root holds

Everything below records a device and inode, or a value derived from one, and is checked at open. Every kind is covered.

Service root (`runtime/service`):

| Owner | Where | What it binds |
|---|---|---|
| Runtime catalog | root xattr `user.abcp.rcat-v1` (`RCG1`, binary) | the root, `catalog/`, `catalog/runs/`, `active/`, `config/`, `catalog/.lock`, `catalog/.run-namespaces.jsonl` |
| | `catalog/runs` xattr `user.abcp.rcat-runs-v1` | the root, the issuance history, its count and chain head |
| | `catalog/.run-namespaces.jsonl` | each run's directory, `attempts/` and identity file (V2), or its directory and `attempts/` (legacy V1); hash chain |
| | `catalog/runs/<run>/.namespace.identity.json` | the run's directory and `attempts/` |
| | `catalog/runs/<run>/run.json` | the run's ledger directory and `events.jsonl` (`ledger_generation`), outside the root |
| Action journal | root xattrs `…journal-generation-v1`, `…journal-runs-generation-v1` | `actions/`, `actions/.lock`, `actions/request-index/`, `actions/.run-generations.jsonl` and their identity files; the run history's count and head |
| | `.actions.identity.json`, `actions/.lock.identity.json`, `actions/.request-index.identity.json`, `actions/.run-generations.identity.json` | one object each |
| | `actions/.run-generations.jsonl` | each `actions/<run>/` directory; hash chain |
| | `actions/request-index` xattr `…request-shard-registry-v1` | the root (and which shards exist) |
| | each shard `actions/request-index/<xx>` xattr `…request-shard-generation-v1`, `.<xx>.identity.json` | the shard, its identity file and its issuance history; count and head |
| | `actions/request-index/<xx>/.issuance-history.jsonl` | each request identity file; hash chain |
| Read-model resource guard | root xattr `…resource-generation-v1` (`RRG1`, binary) | `read-model-resource-guard/`, `ledger/`, `snapshot/`, their identity files, both slot identity files and all 12 slot locks |
| | `.read-model-resource-guard.identity.json`, `read-model-resource-guard/.ledger.identity.json`, `.snapshot.identity.json` | one directory each |
| | `read-model-resource-guard/{ledger,snapshot}/.slot-identities.json` | each slot lock file |
| Activity | `activity.namespace.json` | `activity/`'s device, inode, birth time and inode generation |
| | `activity/initializations.json` | `activity/`'s device and inode; each run's registration digest (which holds its ledger generation) |
| | `activity/sequence` | the registry's digest |
| | `activity/<run>.jsonl.anchor.json` | the log file's device, inode, birth time and inode generation; the log's chain head |
| | `activity/<run>.jsonl` | the run's registration digest in its header, so its whole checksum chain |
| | `activity-sidecars/sidecar-*/owner.json` | `activity-sidecars/`'s device and inode |

Each registered run's ledger directory (`runtime/ledger/<run>/`, named by `run.json`):

| Where | What it binds |
|---|---|
| directory xattr `user.abcp.ledger.run-transition-v1.<sha256("events.jsonl")>` (`RTG1`, binary) | the directory, `events.jsonl`, `events.jsonl.run-locks/` and its registry |
| `events.jsonl.run-locks/.lock-identities-v1` (`RTR1`) | each run-transition lock file |
| `events.jsonl.run-locks/<sha256(run)>.lock` (`RLI1`) | the lock file itself |

Everything else in the root holds no identity: `admissions/`, `previews/` (its hash chain and `head`), `evictions/`,
`forgotten/`, `holds/`, `marker-reviews/`, `appwatch/`, the journal's segments and request identities, run attempts and
owner leases. Those come across as they are.

Older forms that a current `abcp serve` converts on its first open (a shard authority still on the root, the catalog's
run authority on the root, the catalog's state 2) are refused by `relocate-manifest`: start the current ABCP once on the
old host, stop it, then make the manifest. Legacy V1 lines of the catalog's history are permanent and supported.

## `abcp relocate-manifest --service-root <root> --out <file>`

Run on the old host with that root's ABCP stopped. It writes only `<file>`, which must not exist and must not be inside
the root or a ledger directory; it is created `0600`.

1. **It refuses while an ABCP holds the root.** It takes, without waiting, the locks `abcp serve` holds for its life
   (`activity.namespace.json`, `activity/.lock`, `previews/owner.lock`, `activity-sidecars/.lock`) and the ones every
   catalog, journal and resource-guard operation takes (the root directory's lock, `catalog/.lock`, `actions/.lock`,
   `read-model-resource-guard/`), and holds them to the end. An owner lease in `active/` whose process is alive
   (`runtimecatalog.VerifyLiveOwner`) refuses it too.
2. **It checks that the root is whole where it is.** Every anchor above is read, decoded and checked by the package that
   owns it, against the objects it names, and encoded again from those objects. Each must come out byte for byte as it
   is stored. This proves the root opens, and that `relocate` will write anchors in exactly the format ABCP reads.
   A prepared or initializing authority, a staged identity, a temporary or a partial history tail refuses it.
3. **It writes the manifest**, `ServiceRootRelocationManifestV1`:
   - the service root's canonical path, its device and inode, the user's uid and the host's boot id;
   - the anchored namespaces: the root itself, `catalog/`, `active/`, `config/`, `actions/`,
     `read-model-resource-guard/`, `activity/`, `activity-sidecars/`, the root's identity files and each registered run's
     ledger directory;
   - every object in them: relative path, type, mode, owner uid, size, device and inode, the SHA-256 of a file's bytes,
     and its `user.*` extended attributes. No symlink is accepted anywhere, nor any other kind of object;
   - the names and types of the root's other entries (`admissions/`, `previews/`, …), so none goes missing;
   - every anchor: its kind, its file or attribute and the SHA-256 of its bytes, and the identity it records for each
     path it names;
   - the heads: the catalog's run-namespace chain, the journal's run and shard chains, the activity sequence, the
     preview journal's `head` and each ledger's size and SHA-256.

## `abcp relocate --service-root <root> --manifest <file>`

Run on the new host, after the copy (`rsync -aX`: the anchors in extended attributes must come across), at the same path:
ABCP's records name absolute paths (ledgers, evidence, the product repository), so a root is moved, not renamed.

1. **It refuses while an ABCP runs on that root**, as above, and holds the same locks while it checks and swaps.
2. **It refuses a root still on its own disk.** When the root's device and inode, and every anchored object's, are the
   ones the manifest recorded, the anchors already match: it says so and exits 3, without reporting success.
3. **It checks the moved root against the manifest before trusting anything in it:**
   - the manifest is a `0600` file of the running user, of this kind and version, for this path, and the root's own
     anchors name the root the manifest was made from (otherwise: "a manifest from another root");
   - every path, type, mode (`0700` directories, `0600` files), owner (the running user), link count, size, SHA-256
     and extended attribute is the manifest's; nothing is missing and nothing is extra in an anchored namespace; no
     symlink, no other kind of object, no path outside its namespace;
   - the anchors are read and checked again by their own packages (every hash chain, every identity digest, every record
     against the object it names), with the manifest's identities, and their heads are the manifest's.
4. **It rewrites every anchor, all or nothing,** under those locks:
   1. *Stage.* Each anchor file is written whole to a new file on its own filesystem, outside every directory an
      anchor's owner lists: `relocation/work/<n>.new` in the service root, or `.relocate-<n>.new` in the run's ledger
      directory for a ledger's anchors (`0600`, synced). The staged files are created first, so their inodes are known
      before any content that records them is computed. `relocation/pending.json` lists every change (paths, staged
      and backup names and identities, old and new SHA-256, each attribute's old and new bytes) and is synced before
      the first staged file exists.
   2. *Commit.* `relocation/applying` is created and synced. From here on every open of the catalog, the journal and the
      resource guard refuses ("a relocation of this service root is in progress"), so no ABCP sees a mix.
   3. *Swap.* Each anchor file is renamed to its backup name (`…old`) and its staged file renamed into its place, each
      rename synced; each attribute is set. A crash before the commit leaves every anchor as copied (the next
      `relocate` discards the stage and starts again); a crash after it is finished by the next `relocate`, which moves
      every file and attribute to the new set, whatever step it stopped at, and refuses any state it did not leave.
   4. *Check.* `relocation/applying` is removed and the root is opened as ABCP opens it: `runtimecatalog.Open` and
      every run, attempt and registration; the action journal; the resource guard; the activity store and every run's
      log; each run's ledger by its registered generation and its run-transition locks. A failure puts every old file
      and attribute back (the backups are the copied objects themselves, inodes included) and reports it.
   5. *Record.* The move is appended to ABCP's own relocation ledger, then the backups and `pending.json` are removed.
      A crash after the record only finishes the clean-up; the move is recorded once.
5. **The record.** `relocation/history.jsonl` (a hash chain, with `relocation/head`) gets one
   `ServiceRootRelocationV1` line: the sequence and prior record's SHA-256, when, the command and its arguments, the
   manifest's SHA-256 and creation time, the root's old and new device and inode, how many objects and anchors, each
   head's old and new value, and the SHA-256 of `relocation/<seq>.identities.json`, which lists every object's old and
   new device and inode. The manifest is kept as `relocation/<seq>.manifest.json`.

Afterwards `abcp serve` opens the root as before. `abcp relocate` exits 0 when relocated, 3 when there was nothing to
relocate and 1 when refused or undone; it prints the root, the manifest's SHA-256, the old and new root identities,
the objects checked, the files and attributes rewritten and the record's sequence.

## What a move still changes

- **Projection revisions and ledger cursors.** A run's projection revision and its event and timeline cursors are
  derived from its ledger file's live device and inode (`ledger-dev-<d>-inode-<i>`, `readmodel.projectionRevision`). They
  change once, for every run, at the move; a cursor taken before it answers that the lineage changed. Repo C must take a
  new revision with no new events as the same run, and read again from the start.
- **A build interrupted by the move.** Activity's provider proofs record the identity of Ralphex's progress file in the
  build's worktree, outside the root. A build stopped by the move and resumed on the new host would record its provider
  detail as unknown. Move with no build running.
- **Docker.** A hosted app's data volumes and the preview images live in Docker, not in the root; the move copies them on
  its own. Previews of the old host are ended as at every restart.
- **The new host's filesystem.** Activity anchors its logs by birth time (`statx`) and inode generation
  (`FS_IOC_GETVERSION`) as well as device and inode. ext4, the VPS's, has both; on a filesystem without them
  `relocate` refuses, and ABCP's activity store could not anchor a log there anyway. Check the AWS volume is ext4.

## Preview proofs say why they failed

On the AWS host ABCP approved a different handful of its 15 preview profiles at each start and logged nothing about why.
`proveProfiles` now logs one line per profile whose proof failed:

```text
abcp preview proof id=<profile> available=false step=<step> elapsed=<ms>ms [check=<check>] [deadline=true]
```

`step` is one of `host-support`, `runtime-available`, `source-mount`, `pages`, `volume`, `start`, `health`, `isolation`
(with `check`: `probe-tools`, `routes`, `default-route`, `external`, `host`, `egress-proxy`, `egress-counts`) or
`cleanup`; `deadline=true` when the proof's 30 s ran out. As the file's rule says, the line never holds a Docker ID, an
endpoint or a path, nor a command's output.

## Tests

- `internal/relocation`: a runtime folder built by the real packages (a catalog with runs, attempts and retired owner
  leases; the journal with an action in each run; the resource guard; activity logs; each run's ledger with a
  transition and its run-transition lock) is copied to the same path with new inodes, as `rsync -aX` to another host
  would, and relocates. It did not open before; afterwards the catalog, journal, guard, activity store and ledgers open,
  and take new writes (an attempt, a resumed run's registration, a ledger transition, an action, an activity event);
  the moved root's own `relocate-manifest` is accepted. A tampered file, a missing object, an extra object (in the root
  and in a ledger), two swapped directories, a symlink, a wrong file or directory mode, a lost extended attribute (and
  the root's), a manifest from another root and an unprotected manifest: each refused, with the runtime folder
  unchanged object for object, inodes included. A held lock (the root's, the catalog's, the journal's, the activity
  store's), `serve`'s activity store and a live run owner: refused. The root still on its own disk: nothing to
  relocate, nothing written. A crash (a subprocess that exits there) at each of 12 steps, from the first record to the
  clean-up: ungated, the root's anchors are all as copied or all new, never a mix; gated, the catalog and journal refuse
  to open; the next `relocate` finishes it, records it once and the root opens. A failed check puts the copied objects
  back exactly, and `relocate` then succeeds.
- `internal/runtimecatalog`: a history mixing a legacy V1 line with V2 lines re-encodes byte for byte and relocates,
  the legacy line kept legacy; an unfinished issuance is refused.
- `internal/activity`: a log with a provider proof, a registration that changes with the move and a sidecar folder
  left by a stopped controller relocate; the events and proof come across, and the next start removes the folder.
- `cmd/abcp`: `relocate-manifest` and `relocate` exit codes (0, 1, 2, 3).
- `internal/preview`: the reason line for each step (host support, runtime, source mount, pages, volume, start,
  isolation, health, cleanup, a spent deadline), holding no path or ID; a proved profile logs nothing.

## Rehearsal 2 (each step after the owner's word)

1. On the VPS, in a short window with no build running: stop ABCP; `abcp relocate-manifest --service-root
   /home/devagent/local-integration/repo-c-abcp/runtime/service --out <file>`; start ABCP again. This proves on the
   live root that every anchor re-encodes byte for byte.
2. Copy the root (`rsync -aX`), the ledger and evidence roots and the manifest to the AWS host, at the same paths.
3. On the AWS host, with ABCP stopped: `abcp relocate --service-root … --manifest <file>`, then start ABCP.
4. Check: an old run is known (`GET /v1/runs/{run}` and its events); a hosted app's state is present but not started
   (the guard rules); an old preview's pointer resolves (a preview of an old run's checkpoint is created and served).
