# Testing

This document describes how tests are run, how output is captured, and where to
find logs. Run checks through `bash ./tests/run.sh`. On failure, read
`tests/logs/latest/failures.txt` first. Never re-run to see more output.

## The unified runner

`bash ./tests/run.sh` is the single entry point. Each invocation writes run
artifacts under `tests/logs/runs/<run-id>/` and prints a short summary.

```bash
bash ./tests/run.sh                              # default CI-parity preset
bash ./tests/run.sh --unit --vet                 # pick specific tiers
bash ./tests/run.sh --all                        # every tier, including smoke
bash ./tests/run.sh --smoke                      # slow gated tests only
bash ./tests/run.sh -run 'TestSend|TestReply'    # forward a Go test regex
bash ./tests/run.sh --exact TestName             # select one exact test
bash ./tests/run.sh --last                       # reprint the latest summary
bash ./tests/run.sh --full TestName              # read one test's saved detail
bash ./tests/run.sh --prune --keep 20            # reclaim space explicitly
bash ./tests/run.sh --list                       # list tiers and flags
```

The default preset is the local CI-parity set — it includes the **lint** and
**js** tiers as well as unit, vet and fmt. The `js` tier needs Node on the host.
The runner uses Python 3 for report formatting.

`make` targets route through the runner so logs are always captured:

```bash
make test        # bash ./tests/run.sh --unit
make test-all    # bash ./tests/run.sh --unit --smoke
make smoke       # bash ./tests/run.sh --smoke
make vet         # bash ./tests/run.sh --vet
make fmt-tests   # bash ./tests/run.sh --fmt   (CI gofmt -l gate)
make fmt         # gofmt -w (rewrites files; not the gate)
```

## Tiers

| Tier | What it runs |
|---|---|
| `unit` | `go test -race -count=1 -timeout=60s -json ./...` |
| `vet` | `go vet ./...` |
| `fmt` | `gofmt -l cmd internal tests dialmx` (fails on output) |
| `lint` | `staticcheck -checks U1000 ./...` (dead code; fails on output) |
| `js` | All sixteen `tests/*.cjs` interaction checks (same set in `tests/run.sh` and CI) |
| `smoke` | slow gated tests with `MAIL_SMOKE=1` |

Fuzz targets live beside the parsers they drive (`tests/unit/mailparse`,
`tests/unit/mxwire`, and in-package `internal/ws`): their seed corpora run as
ordinary unit tests, so the parsers get continuous smoke coverage of malformed
input. Longer fuzzing is manual and advisory, e.g.
`./mammothmail-go.sh test -run Fuzz -fuzz FuzzParseBytes -fuzztime 60s ./tests/unit/mailparse/`.
CI's unit step also writes a coverage profile (`ci-logs/cover.out`, advisory
only, like the deadcode log) summarised into `ci-logs/unit.log`.

The `smoke` tier holds tests that are valuable but expensive, so they are **not**
in the default preset:

- `TestBinaryHTTP2AndSMTP` — compiles and runs the real `dialmx/cmd/receiver`
  binary and drives it over HTTP/2 and SMTP. The local smoke tier runs only this
  receiver package (`./tests/unit/dialmx/receiver/`).

They gate on `tests/support/smoke.Require`, which skips unless
`MAIL_SMOKE=1`. CI runs them as an explicit step so coverage is never
silently lost, and that step adds one thing the local tier does not:
`internal/auth`'s gated production-cost Argon2 tests
(`MAIL_SMOKE=1 go test -race -count=1 -timeout=120s ./internal/auth ./tests/unit/dialmx/receiver/`).
Run that command directly if you need the auth smoke locally.

## Lanes, sizing and overrides

Independent tiers run concurrently in three lanes (A: `unit`/`smoke`, B: `vet`
then `lint`, C: `fmt`, `js`), so wall-clock follows the slowest lane. Every
tier writes only its own `<run>/<tier>/` folder, and each Go tier has a private
container and tmpfs `/tmp`. `<run>/run.log` is a relative-timestamp phase
timeline; `meta.txt` records cores, RAM, image and the active overrides.

| Variable | Default | Effect |
|---|---|---|
| `MAIL_TEST_LANES` | `3` if >= 4 cores, else `1` | `1` = fully serial tiers |
| `MAIL_GO_MEM` | 40% of RAM per container when lanes overlap, else 50% | per-container RAM cap |
| `MAIL_GO_PARALLEL` | `nproc` | Go `-p` / `GOMAXPROCS` |
| `MAIL_GO_TMPFS` | RAM cap (`0` = off) | in-RAM `/tmp` for SQLite churn |
| `MAIL_TEST_TIMEOUT` | `15m` | outer deadline for each test command |
| `MAIL_GO_CACHE` | `~/.cache/mammothmail-go` | build/module caches |

Fast edit loop (seconds): `./mammothmail-go.sh test -mod=readonly -run 'TestName' ./tests/unit/<pkg>/`.

### Measured (6 cores, 26 GB, warm cache unless noted)

| Run | Before | After |
|---|---|---|
| Default preset, warm | 55.6s | 43-45s |
| `unit` alone, warm | 43.3s | 38.9s |
| Default preset, cold caches | 453.5s | 95.0s |

Unit test count (2256 pass, 8 skips, 0 fail) is identical before and after.
The warm suite is CPU-bound under `-race`, so lanes help little there; the big
win is cold/cache-miss runs, where `lint`'s toolchain build overlaps `unit`.
Cold-run caveat: the 453.5s baseline was a first run on a cold cache; the
"after" used a freshly emptied `MAIL_GO_CACHE`.

### Fixed-sleep removal

`TestDialMXStaleVerdictSelfClears` used a real 10s sleep to age a DNS verdict
past the demand floor. `DNSWatcher.SetClock` now lets the test advance an
injected clock instead (10s -> 1.3s), and the test is now `t.Parallel()`.

### Still slow / needs a human decision

- Remaining long poles are CPU-heavy under `-race` (e.g. the 501-message
  empty-trash tests, ~5-8s). Shrinking the fixture size would weaken the
  over-batch-limit check, so it was left alone.
- `tests/unit/httpapp` (~25s) and `tests/unit/app` (~17s) are the critical
  packages; splitting them would be the next lever.
- Tests that stay serial are annotated in-file with `// Serial: <reason>`.

## Run folder layout

Each run includes a concise `summary.txt`, a searchable `failures.txt`,
per-test logs under `detail/<tier>/<package>/`, and complete engine output in
`raw.log`. `tests.txt` lists each test status and elapsed milliseconds.
`timings.txt` ranks test durations, `meta.txt` records the command, Git state,
machine details and toolchain, and `run.log` records phase timestamps. The
append-only history lives at `tests/logs/history.tsv`. `full.log` links to
`raw.log` for compatibility.

Go test outcomes come from structured `go test -json` events. A test that
started but has no completion record is reported as an error. Failed package
loads are recorded as standalone crashes. Crashes are attributed to a test only
when the engine frame points to the test's source file. A mismatch between
started and rendered records marks all counts unreliable.

Tests may use `testreport.Equal(t, got, want)` from
`tests/support/testreport` to record the file and line with expected and actual
values. `testreport.Note(t, message)` adds diagnostics to that test's detail.

## Reading logs without re-running

`tests/logs/latest` points to the newest completed run. Read the failure index
first, then open individual details or the raw engine stream:

```bash
cat tests/logs/latest/failures.txt
bash ./tests/run.sh --last
bash ./tests/run.sh --full TestName
cat tests/logs/latest/timings.txt
tail -n 200 tests/logs/latest/raw.log
```

If test names repeat, `--full` prints qualified identities. `--exact` accepts
a test name or `PACKAGE::TEST`. Slash-separated subtest names are supported.

## Profiling where the unit tier spends its time

`timings.txt` gives per-test times for a run, but to optimise the suite you want
per-package attribution and a machine-readable source. That is what
`tests/scripts/go-test-timings.sh` is for: it runs `go test -json ./...` and
reports total wall time, the slowest packages, and the slowest tests.

```bash
./tests/scripts/go-test-timings.sh              # -race -count=1 -timeout=60s (tier parity)
./tests/scripts/go-test-timings.sh --no-race    # faster pass; relative hotspots only
./tests/scripts/go-test-timings.sh --save-json  # keep raw go test -json under tests/logs/
```

It defaults to the unit tier's CI command (`-race -count=1 -timeout=60s`) so the
numbers match what CI and `run.sh` actually pay, and it exits non-zero if any
test failed. Note that package wall times overlap (packages run in parallel), so
their sum exceeds the tier's wall time — use the per-package ranking, not the sum.

## Retention

Runs are **retained in full** — there is no automatic pruning, so an earlier
run is always available to dig into. Reclaim space explicitly:

```bash
bash ./tests/run.sh --prune --keep 20
```

`tests/logs/history.tsv` is an append-only ledger (timestamp, SHA, branch, dirty
state, tiers, result, elapsed, run dir) that survives pruning — use it for
trends and regression hunting:

```bash
column -t tests/logs/history.tsv | tail -20
```

The prune script never removes the ledger, the `latest` symlink, or the
`tests/fixtures/mammothmail-mx` test fixture.

## CI

CI (`.github/workflows/ci.yml`) runs on native Go, not the Docker runner, for
speed. Each step tees its full output to `ci-logs/` and the folder is uploaded
as the `ci-logs` artifact with `if: always()`, so a failed run's full log is
downloadable without re-running.

CI, release and development-image publish gates also install the locked
OpenClaw plugin dependencies, link the SDK from a separately installed pinned
OpenClaw host, compile the TypeScript and run its Node tests. CI audits the
plugin's production dependencies before linking the host SDK.
Run the same checks from the repository root in Docker (Node 24):

```bash
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp \
  -v "$PWD:/src" -w /src/plugins/openclaw/openclaw-plugin \
  node:24-bookworm sh -ec 'npm ci && npm audit --omit=dev --audit-level=high && npm run setup:sdk && npm run build && npm test'
```

These plugin checks are separate from `tests/run.sh`. Its `js` tier checks
that all three workflows retain the plugin gate and that SMTP port 25 remains
an explicit opt-in in the default Compose file.

## Fixtures

- `tests/fixtures/mammothmail-webhook-contract.json` — the Mammoth Mail/Billbot
  webhook wire contract.
- `tests/fixtures/mammothmail-mx` — the receiver binary measured by the launcher
  RSS test. Gitignored and built on demand with `make mx-fixture`; the test
  skips when it is absent.

## Writing tests

- Go test source lives under `tests/unit/<package>/` as external
  `<package>_test` packages (black-box, public API only). Exceptions that need
  unexported access are documented in-file (e.g. `cmd/server/mxruntime_test.go`).
- Every public API behaviour and every transport adapter needs tests. Critical
  flows need integration tests (inbound delivery, duplicate webhooks, event
  replay, scoped authorization, thread grouping, send/reply, Hermes Relay,
  storage quota enforcement).
- Prefer the smallest tier that would catch a regression.
- Tests that need a database should use `tests/support/testdb`, which hands out
  isolated stores backed by a once-migrated template instead of applying the
  baseline per fixture. Do **not** use it in tests that assert schema/baseline
  behaviour or need a genuinely fresh database.
- Public schema initialization, restart/data preservation and unsupported-schema
  rejection are covered in `tests/unit/dbschema`. Its mail workflow checks run
  against a fresh public database. `internal/dbschema/schema_test.go` exercises
  future additive migrations and rollback through the private runner, without
  production test hooks. These tests require no historical development schema.
- Deliberately slow tests belong behind `tests/support/smoke.Require` so they
  run only in the `smoke` tier.

## Release checks

These are manual and end-to-end checks to run before a release. Automated unit, integration and smoke tests remain the normal development gate. Record any external-provider checks that could not be completed.

### Accounts and permissions

- Create an administrator and multiple inboxes. Verify Read, Assistant and Owner keys have the expected access and cannot reach unrelated inboxes.
- Verify CSRF, secure cookies and session revocation. Create a mailbox user with restricted inbox access.
- Request a send as Assistant, then approve and reject drafts. Verify a request cannot be approved twice and remote-draft mode puts the draft in the connected provider's Drafts folder.

### Receiving and connected mailboxes

- Receive test mail through Direct MX and Tusk MX. Confirm DNS setup, status, inbox routing and unknown-recipient handling.
- Exercise at least one authenticated webhook receiving provider (Mailgun, Cloudflare, Resend or Postmark), including a duplicate delivery.
- Connect Gmail, Microsoft and a generic IMAP mailbox. Check initial sync, later arrivals, folders, labels, attachments and disconnect/reconnect behavior. Test One/Gmail if available.

### Sending and integrations

- Send using configured outbound providers and an attachment. Check sent history and idempotency.
- Verify uncertain outbound delivery is not automatically retried.
- Connect Hermes and OpenClaw, deliver email, reply and reconnect after an interruption.
- Verify webhook notification and raw MIME forward modes, authentication, duplicate handling and skipped messages.
- Give an API client only the base URL and key; verify it can discover permitted operations.

### Recovery and release

- Back up and restore `/data` and any separately supplied encryption key.
- Check the basic resource profile under idle and ingest load, and investigate unexpected memory or CPU growth.
- Record the commit tested, test results and any skipped provider checks in the release notes.
