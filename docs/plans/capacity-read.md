# The capacity read: builds running, builds waiting, and the slots

Date: 2026-11-29

Exact base: `e18f30d` (PR #215)

Status: **draft, not yet live**. It takes effect at an ABCP restart once merged. Repo C design notes `AWS_TELEMETRY.md`
§3.3 and `BUILDER_POOL.md` §4.

## Why

Repo C wants a gauge of builds waiting and running, in CloudWatch and Grafana, read about once a minute, and later the
product's line capacity. Today the only way to know is to list every run (`GET /v1/runs` gives no state) and read each
one (`GET /v1/runs/{run}`): one ledger read per run, about 500 on the live host, most of them ended. And `GET /v1/runs`
says nothing of an admission queued for a passing cause, which is not a run yet.

## What ABCP answers

`GET /v1/capacity`, for any authenticated principal, as `GET /v1/runs`: no body, no query. Any other method answers
`405 method_not_allowed`. Without an admission profile file (no build is launched) the route answers
`501 unsupported_capability`; a count that cannot be taken answers `503 capacity_unavailable`, retryable.

```json
{"schema_version":1,"at":"2026-11-29T10:00:00Z","slots":{"local":3,"builders":0},
 "running":2,"waiting_for_slot":1,"queued_for_cause":0,"oldest_wait_seconds":740,"unknown":0}
```

| Field | What it is |
|---|---|
| `at` | when the counts were taken (UTC, to the second); an answer is kept for at most 5 seconds |
| `slots.local` | `abcp serve --parallel-runs`, the run slots of the product repository (every profile on the live host builds in the same one) |
| `slots.builders` | always 0: there are no builder hosts yet |
| `running` | live runs holding a slot |
| `waiting_for_slot` | live runs that take a slot next |
| `queued_for_cause` | admissions queued for a passing cause, not launched yet |
| `oldest_wait_seconds` | age of the oldest run waiting for a slot or queued for a cause; 0 when none |
| `unknown` | live runs, and queue entries, whose state could not be read |

## Where each number comes from

**Which runs are read.** A run that has not ended has an owner: `abcp run` installs an owner record in the runtime
catalog (`active/<run>.json`, `ActiveOwnerLeaseV1`) when it registers, before its first event, and retires it when it
ends. The record names the owner's exact process, so an owner that died (an interrupted run) is told apart from a live
one. The count lists the records that are not retired and reads only the runs whose owner process lives. A run that
ended is never opened.

The other places looked at do not know: the admission controller keeps nothing in memory of the runs it launched (it
starts each one and lets it go), and the read model keeps no cache (every read is a fresh ledger read).

**What state a live run is in.** Its ledger, read as the read model reads it for `GET /v1/runs/{run}`, with all its
checks, but without the ledger's lock (below). A run asks for its slot in the state it is in at that moment
(`internal/run`, `Runner.Run`):

- a new build in `RUN_CREATED`, and it then sets up in `AUTHORITY_VALIDATED` with its slot held (its own clone of the
  repository);
- a build resumed after a human decision in `AUTHORITY_VALIDATED`, entered from the decision;
- a build resumed after an interruption in `RECOVERY_REQUIRED`;
- a build's fresh attempt in `RETRYING`.

The builder runs in `EXECUTION_STARTING` and `IMPLEMENTING`, and the slot is let go when it exits. So:

- **running**: `EXECUTION_STARTING`, `IMPLEMENTING`, and `AUTHORITY_VALIDATED` entered from `RUN_CREATED`;
- **waiting for a slot**: `RUN_CREATED`, `RECOVERY_REQUIRED`, `RETRYING`, and `AUTHORITY_VALIDATED` entered from
  anything else. A resumed build or a fresh attempt sets up in the same state once it has its slot, which the ledger
  cannot tell from waiting: it counts as waiting until its builder starts;
- **neither**: a live run paused for a decision, finishing after its builder (acceptance and the rest), or ended and
  about to exit. `CAPACITY_WAIT` is never entered.

A live run whose ledger cannot be read, or whose state this binary does not know, is counted as **unknown**, never as
running or waiting. For the moment between its registration and its first event, a new run reads so too.

**Queued for a cause.** The admission queue's entries (`admissions/queued/<run>.json`, `AdmissionQueueEntryV1`) in state
`QUEUED`. An expired entry is not counted. An entry whose run has registered and lives is left to the run (its entry
goes at the queue's next pass). An entry that cannot be read counts as unknown.

**Oldest wait.** From timestamps ABCP already records: for a run, the time it entered its waiting state (the
`RUN_CREATED` event, or the transition into the state); for a queued admission, its `queued_since`. A build resumed
after an interruption waits from when it was stopped.

## What it costs

- **Per count:** the catalog's owner records are read once each, under the catalog's own lock, as every catalog read
  takes it. With 500 records that is about 15 ms on a test machine, where one page of `GET /v1/runs` takes about
  40 ms. Then the registration and ledger of each live run, one at a time: a few, and never more than 256, the catalog's
  ceiling of live owners. Then the queue's folder, which is usually empty.
- **At most once every 5 seconds:** an answer is kept for 5 seconds, and concurrent requests share one count. A count
  that fails is not kept.
- **No lock a run needs while it builds.** A run's ledger is read as its whole lines, without the lock the run takes to
  append to it: the ledger only grows, by whole lines, so a line still being written is left out and what is read is the
  ledger as it was a moment before. The count does not use the service root's shared snapshot slots either, and never
  touches the run slots, the repository's setup lease or a launch lock: it has no path to them. The catalog's lock,
  which a run takes only to register at its start and retire at its end (waiting up to 2 seconds), is held as briefly
  as for any catalog read.
- **Read only:** nothing is written and no file is made (the catalog's lock-time recovery of a write a crash
  interrupted is its own, as at every catalog read).

## What stays the same

- `GET /v1/capabilities` is unchanged, since Repo C reads it strictly. Repo C learns that ABCP answers capacity from the
  route itself: an older ABCP answers it 404.
- Admission, the queue, the catalog's records, ledgers and their checks are unchanged. Three read methods are added:
  the catalog's `OwnerLeases`, the read-only ledger's `WholeLines` and the admission queue's `QueuedAdmissions`.

## Tests

- HTTP boundary (`internal/serviceapi`): routed and authenticated like `GET /v1/runs` (any principal), the exact JSON
  shape, `405` on `POST`, `PUT`, `DELETE` and `PATCH`, `400` on a query or a body, `501` without a reader, `503` that
  does not repeat the failure's text, `500` for an answer that does not check.
- Counting (`internal/capacity`): running, setting up, waiting, resumed and retried, queued, unknown, a dead owner's
  run, finished, paused and ended runs not counted, a queued run that registered counted once, the oldest wait; the
  answer kept for less than 5 seconds and counted again at 5, a failed count not kept, no answer without the owners or
  the queue.
- No lock a run needs (`cmd/abcp`): with a real catalog, ledger and live owner process, while every run slot, the setup
  lease, the launch lock, the run-transition lock, the ledger's lock and every shared snapshot slot are held, the count
  answers at once and counts the build running; once its owner is gone, nothing runs. (Checked by hand: with the
  ledger read under its lock instead, the same test waits 2 seconds and counts the build unknown.)
- `OwnerLeases` lists ACTIVE and CLOSING owners in run order, not retired ones, and fails closed on a record that does
  not check; `WholeLines` reads under a held lock and leaves out half a line; `QueuedAdmissions` lists queued entries,
  not expired ones, counts an unreadable one and writes nothing.

## Rollout

Merge on the owner's word, then restart `abcp serve` at a moment no build is executing. Check: `GET /v1/capacity`
answers `slots.local` 3, and `running` matches the builds the operator sees running; `GET /v1/capabilities` answers as
before.
