#!/bin/bash
# tests/run.sh — unified test runner for mammothmail.
#
# Runs selected tiers, keeps structured results and raw output in
# tests/logs/runs/<UTC-ts>-<tiers>/, and prints a short summary.
# Read failures.txt first. Use --full or --last to inspect saved results.
#
# Usage:
#   ./tests/run.sh                      # default preset: unit + vet + fmt + lint + js
#   ./tests/run.sh --unit --vet         # pick specific tiers
#   ./tests/run.sh --all                # every tier
#   ./tests/run.sh --smoke              # slow gated tests only (opt-in)
#   ./tests/run.sh --last               # reprint the newest completed summary
#   ./tests/run.sh --full TEST          # print one test's saved detail
#   ./tests/run.sh --prune --keep N     # prune old runs explicitly
#   ./tests/run.sh --list               # list tiers and exit
#
# Tiers (mirror .github/workflows/ci.yml):
#   unit     Go unit/integration tests (test -race -count=1 -json ./...)
#   vet      Go static analysis (vet ./...)
#   fmt      gofmt gate (gofmt -l cmd internal tests dialmx, fail on output)
#   lint     dead-code gate (staticcheck -checks U1000 ./...)
#   js       JavaScript interaction checks in tests/*.cjs
#   smoke    slow gated tests (MAIL_SMOKE=1): the process-level receiver
#            binary smoke. Deliberately NOT part of the default preset.
#
# Run artifacts include summary.txt, failures.txt, tests.txt, timings.txt,
# raw.log, meta.txt, and detail/<tier>/<package>/<test>.log.
#
# Retention: runs are kept in full (no automatic pruning) so an agent can
# always dig into an earlier run. Reclaim space explicitly with:
#   ./tests/run.sh --prune --keep 20
# tests/logs/history.tsv is an append-only ledger that survives pruning.
#
# Python 3 formats Go's structured events and per-test artifacts.

set -eu

REPO_ROOT=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
cd "$REPO_ROOT"

RUNS_DIR="tests/logs/runs"
LATEST_LINK="tests/logs/latest"
HISTORY="tests/logs/history.tsv"

# --- mode flags -----------------------------------------------------------
SHOW_LAST=0
DO_PRUNE=0
PRUNE_KEEP=""
FULL_TEST=""
FILTER=""
FILTER_MODE=""
REPORTER=tests/scripts/test-report.py
LIMIT=${MAIL_TEST_TIMEOUT:-15m}

# --- tier selection -------------------------------------------------------
declare -A TIER_SELECTED=()
ALL_TIERS=(unit vet fmt lint js smoke)

args=("$@")
i=0
while [ "$i" -lt "${#args[@]}" ]; do
    arg="${args[$i]}"
    case "$arg" in
        --unit)     TIER_SELECTED[unit]=1 ;;
        --vet)      TIER_SELECTED[vet]=1 ;;
        --fmt)      TIER_SELECTED[fmt]=1 ;;
        --lint)     TIER_SELECTED[lint]=1 ;;
        --js)       TIER_SELECTED[js]=1 ;;
        --smoke)    TIER_SELECTED[smoke]=1 ;;
        --all)      for t in "${ALL_TIERS[@]}"; do TIER_SELECTED[$t]=1; done ;;
        --last)     SHOW_LAST=1 ;;
        --prune)    DO_PRUNE=1 ;;
        --keep|--full|-run|--run|--exact)
            i=$((i + 1))
            if [ "$i" -ge "${#args[@]}" ] || [ -z "${args[$i]}" ]; then
                echo "tests/run.sh: $arg requires an argument" >&2
                exit 2
            fi
            case "$arg" in
                --keep) PRUNE_KEEP="${args[$i]}" ;;
                --full) FULL_TEST="${args[$i]}" ;;
                *) FILTER_MODE="$arg"; FILTER="${args[$i]}" ;;
            esac
            ;;
        -run=*|--run=*) FILTER_MODE=-run; FILTER="${arg#*=}" ;;
        --list)
            echo "Tiers: ${ALL_TIERS[*]}"
            echo "Flags:  --unit --vet --fmt --lint --js --smoke --all"
            echo "Modes:  --last | --full TEST | --prune --keep N | --list"
            exit 0
            ;;
        -h|--help)
            sed -n '2,/^$/p' "$0" | sed 's/^# \{0,1\}//'
            exit 0
            ;;
        *)
            echo "tests/run.sh: unknown flag '$arg' (try --help)" >&2
            exit 2
            ;;
    esac
    i=$((i + 1))
done

# --- read-only modes -------------------------------------------------------
newest_run() {
    local candidate
    while IFS= read -r candidate; do
        [ -f "${candidate%/}/summary.txt" ] && {
            printf '%s\n' "${candidate%/}"
            return
        }
    done < <(ls -1dt "$RUNS_DIR"/*/ 2>/dev/null || true)
}

if [ "$SHOW_LAST" -eq 1 ] || [ -n "$FULL_TEST" ]; then
    latest=$(newest_run)
    if [ -z "${latest:-}" ] || [ ! -f "$latest/summary.txt" ]; then
        echo "tests/run.sh: no completed runs under $RUNS_DIR/" >&2
        exit 1
    fi
    if [ -n "$FULL_TEST" ]; then
        exec python3 "$REPORTER" full "$latest" "$FULL_TEST"
    fi
    echo "run:     $latest/"
    echo "summary: $latest/summary.txt"
    echo "timings: $latest/timings.txt"
    echo "full:    $latest/full.log"
    [ -f "$latest/meta.txt" ] && echo "meta:    $latest/meta.txt"
    echo
    cat "$latest/summary.txt" 2>/dev/null || echo "(no summary.txt)"
    echo
    if [ -f "$HISTORY" ]; then
        echo "recent history ($HISTORY):"
        tail -n 5 "$HISTORY"
    fi
    exit 0
fi

# --- explicit pruning -----------------------------------------------------
if [ "$DO_PRUNE" -eq 1 ]; then
    if [[ ! "$PRUNE_KEEP" =~ ^[1-9][0-9]*$ ]]; then
        echo "tests/run.sh: --prune requires --keep N with N >= 1" >&2
        exit 2
    fi
    KEEP_RUNS="$PRUNE_KEEP" KEEP_GO="$PRUNE_KEEP" . tests/scripts/prune-test-logs.sh
    echo "pruned $RUNS_DIR/ to the newest $PRUNE_KEEP runs" >&2
    exit 0
fi
if [ -n "$PRUNE_KEEP" ]; then
    echo "tests/run.sh: --keep requires --prune" >&2
    exit 2
fi

TEST_ARGS=()
TEST_PACKAGES=(./...)
FILTER_PACKAGE=""
FILTER_NO_MATCH=0
if [ -n "$FILTER_MODE" ]; then
    if [ "${#TIER_SELECTED[@]}" -eq 0 ]; then TIER_SELECTED[unit]=1; fi
    if [ -z "${TIER_SELECTED[unit]:-}${TIER_SELECTED[smoke]:-}" ]; then
        echo "tests/run.sh: $FILTER_MODE requires unit or smoke" >&2
        exit 2
    fi
    if [ "$FILTER_MODE" = "--exact" ]; then
        if [[ "$FILTER" == *::* ]]; then
            FILTER_PACKAGE="${FILTER%%::*}"
            FILTER="${FILTER#*::}"
            if [[ "$FILTER_PACKAGE" == -* || -z "$FILTER_PACKAGE" || -z "$FILTER" ]]; then
                echo "tests/run.sh: --exact expects TEST or PACKAGE::TEST" >&2
                exit 2
            fi
        fi
        FILTER=$(python3 "$REPORTER" exact "$FILTER")
        if [ -n "$FILTER_PACKAGE" ]; then
            if [ -z "${TIER_SELECTED[unit]:-}" ]; then
                echo "tests/run.sh: --exact PACKAGE::TEST requires --unit" >&2
                exit 2
            fi
            case "$FILTER_PACKAGE" in
                ./*) ;;
                github.com/dellarb/mammothmail/*)
                    FILTER_PACKAGE="./${FILTER_PACKAGE#github.com/dellarb/mammothmail/}"
                    ;;
                *)
                    echo "tests/run.sh: --exact package must be a repository path" >&2
                    exit 2
                    ;;
            esac
            TEST_PACKAGES=("$FILTER_PACKAGE")
        fi
    fi
    TEST_ARGS=(-run "$FILTER")
fi

# default preset: CI parity (gofmt + vet + lint + test -race). Use --all for everything.
if [ "${#TIER_SELECTED[@]}" -eq 0 ]; then
    TIER_SELECTED[unit]=1
    TIER_SELECTED[vet]=1
    TIER_SELECTED[fmt]=1
    TIER_SELECTED[lint]=1
    TIER_SELECTED[js]=1
fi

SELECTED=()
for t in "${ALL_TIERS[@]}"; do
    [ -n "${TIER_SELECTED[$t]:-}" ] && SELECTED+=("$t")
done

# --- run id + folder ------------------------------------------------------
TS=$(date -u +%Y%m%dT%H%M%S.%N)-$$
TIER_LABEL=$(IFS=,; echo "${SELECTED[*]}")
RUN_DIR="${RUNS_DIR}/${TS}-${TIER_LABEL}"

for t in "${SELECTED[@]}"; do
    mkdir -p "$RUN_DIR/$t"
done

# --- run metadata ---------------------------------------------------------
git_sha="unknown"
git_branch="unknown"
git_dirty="unknown"
if git rev-parse --git-dir >/dev/null 2>&1; then
    git_sha=$(git rev-parse HEAD 2>/dev/null || echo unknown)
    git_branch=$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)
    if [ -n "$(git status --porcelain 2>/dev/null)" ]; then
        git_dirty="dirty"
    else
        git_dirty="clean"
    fi
fi
image_id=$(docker image inspect mammothmail-go:1.27 --format '{{.Id}}' 2>/dev/null || echo "not-built")

{
    printf 'command:  '; printf ' %q' bash ./tests/run.sh "$@"; echo
    echo "disk:     $(df -Pk . | tail -1)"
    echo "node:     $(node --version 2>/dev/null || echo unavailable)"
    echo "docker:   $(docker --version 2>/dev/null || echo unavailable)"
    echo "go:       $(./mammothmail-go.sh version 2>/dev/null | head -1 || echo unavailable)"
    echo "run_id:    ${TS}-${TIER_LABEL}"
    echo "started:   $(date -u +%Y-%m-%dT%H:%M:%SZ)"
    echo "host:      $(hostname 2>/dev/null || echo unknown)"
    echo "tiers:     ${TIER_LABEL}"
    echo "git_sha:   ${git_sha}"
    echo "git_br:    ${git_branch}"
    echo "git_state: ${git_dirty}"
    echo "image:     ${image_id}"
    echo "cores:     $(nproc 2>/dev/null || echo unknown)"
    echo "mem_kb:    $(awk '/^MemTotal:/{print $2}' /proc/meminfo 2>/dev/null || echo unknown)"
    echo "go_image:  ${MAIL_GO_IMAGE:-mammothmail-go:1.27}"
    echo "timeout:   ${LIMIT}"
    echo "env:       MAIL_TEST_LANES=${MAIL_TEST_LANES:-auto} MAIL_GO_MEM=${MAIL_GO_MEM:-auto} MAIL_GO_PARALLEL=${MAIL_GO_PARALLEL:-auto} MAIL_GO_TMPFS=${MAIL_GO_TMPFS:-auto}"
} > "$RUN_DIR/meta.txt"

# --- run tiers ------------------------------------------------------------
declare -A TIER_RC=()
declare -A TIER_ELAPSED=()
declare -A TIER_FIRST_ERROR=()

run_start=$(date +%s.%N)

# --- lanes ----------------------------------------------------------------
# Tiers share no mutable state (each writes only its own $RUN_DIR/<tier>/, the Go
# build cache is concurrency-safe, and each Go tier gets its own container with a
# private tmpfs /tmp), so independent tiers run at the same time instead of
# back to back. Wall-clock converges on the slowest lane, not the sum.
#   lane A: unit            (the long pole)
#   lane B: vet, lint       (Go containers; run in order so only 2 Go containers
#                            are ever live at once)
#   lane C: fmt, js         (light; fmt is a Go container but sub-second)
# MAIL_TEST_LANES=1 restores the old fully serial behaviour (also the right
# choice on a 1-2 core host, where lanes only add contention). Default: parallel
# when the host has >= 4 cores. smoke stays in lane A after unit, never beside it:
# it compiles and runs a real binary and is timing-sensitive.
LANES="${MAIL_TEST_LANES:-auto}"
if [ "$LANES" = "auto" ]; then
    cores=$(nproc 2>/dev/null || echo 1)
    case "$cores" in ''|*[!0-9]*) cores=1 ;; esac
    if [ "$cores" -ge 4 ]; then LANES=3; else LANES=1; fi
fi
case "$LANES" in ''|*[!0-9]*) LANES=1 ;; esac

# Each concurrent Go container gets its own RAM ceiling. Left at the wrapper's
# default (half of RAM each) three containers could legitimately claim more than
# the host has, so when lanes overlap, default each to 40% of RAM. Overridable
# with MAIL_GO_MEM (explicit value always wins).
if [ "$LANES" -gt 1 ] && [ -z "${MAIL_GO_MEM:-}" ]; then
    mem_kb=$(awk '/^MemTotal:/{print $2}' /proc/meminfo 2>/dev/null || echo 0)
    case "$mem_kb" in ''|*[!0-9]*) mem_kb=0 ;; esac
    if [ "$mem_kb" -gt 0 ]; then
        g=$(( mem_kb * 4 / 10 / 1024 / 1024 ))
        [ "$g" -lt 2 ] && g=2
        export MAIL_GO_MEM="${g}g"
    fi
fi

# Relative-timestamp phase log: one scan shows where wall-clock went.
RUN_LOG="$RUN_DIR/run.log"
rlog() { printf '[%7.1fs] %s\n' "$(awk "BEGIN {printf \"%.1f\", $(date +%s.%N) - $run_start}")" "$*" >> "$RUN_LOG"; }
rlog "run start tiers=${TIER_LABEL} lanes=${LANES} mem_cap=${MAIL_GO_MEM:-default} cores=$(nproc 2>/dev/null || echo ?)"

# run_tier <tier>: runs one tier, records rc and elapsed under its run folder.
run_tier() {
    local t="$1" rc=0 tier_start tier_end
    echo "  running $t ..." >&2
    rlog "$t start"
    tier_start=$(date +%s.%N)
    case "$t" in
        unit)
            # -json provides structured test records. Go's own timeout reports
            # panics and goroutine stacks for tests that do not finish.
            # -mod=readonly fails loudly instead of silently rewriting go.mod
            # when a gitignored scratch package (e.g. under tests/logs) imports
            # something the module does not require.
            MAIL_TEST_DIR="$RUN_DIR/unit" MAIL_GO_CIDFILE="$PWD/$RUN_DIR/unit/container.id" \
                timeout --kill-after=10s "$LIMIT" ./mammothmail-go.sh test -mod=readonly -race -count=1 -timeout=60s -json \
                "${TEST_ARGS[@]}" "${TEST_PACKAGES[@]}" >/dev/null 2>&1 || rc=$?
            if [ -f "$RUN_DIR/unit/container.id" ]; then
                if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then
                    docker rm -f "$(cat "$RUN_DIR/unit/container.id")" >/dev/null 2>&1 || true
                fi
                rm -f "$RUN_DIR/unit/container.id"
            fi
            cp "$RUN_DIR/unit/out.log" "$RUN_DIR/unit/raw.log"
            python3 "$REPORTER" go "$RUN_DIR/unit/raw.log" "$rc" >"$RUN_DIR/unit/records.log"
            if [ "$FILTER_MODE" = "--exact" ] &&
                ! grep -q '^BEGIN ' "$RUN_DIR/unit/records.log" &&
                ! grep -q '^TEST CRASH ' "$RUN_DIR/unit/records.log"; then
                sed -i '$d' "$RUN_DIR/unit/records.log"
                printf 'TEST CRASH @filter 0\nSUMMARY 1\n' >>"$RUN_DIR/unit/records.log"
                rc=1
                FILTER_NO_MATCH=1
            fi
            ;;
        vet)
            MAIL_TEST_DIR="$RUN_DIR/vet" MAIL_GO_CIDFILE="$PWD/$RUN_DIR/vet/container.id" \
                timeout --kill-after=10s "$LIMIT" ./mammothmail-go.sh vet -mod=readonly ./... >/dev/null 2>&1 || rc=$?
            if [ -f "$RUN_DIR/vet/container.id" ]; then
                if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then
                    docker rm -f "$(cat "$RUN_DIR/vet/container.id")" >/dev/null 2>&1 || true
                fi
                rm -f "$RUN_DIR/vet/container.id"
            fi
            ;;
        fmt)
            # CI gate: gofmt -l prints unformatted files; empty output = pass.
            MAIL_TEST_DIR="$RUN_DIR/fmt" MAIL_GO_CIDFILE="$PWD/$RUN_DIR/fmt/container.id" \
                timeout --kill-after=10s "$LIMIT" ./mammothmail-go.sh gofmt -l cmd internal tests dialmx >/dev/null 2>&1 || rc=$?
            if [ -f "$RUN_DIR/fmt/container.id" ]; then
                if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then
                    docker rm -f "$(cat "$RUN_DIR/fmt/container.id")" >/dev/null 2>&1 || true
                fi
                rm -f "$RUN_DIR/fmt/container.id"
            fi
            if [ "$rc" -eq 0 ] && [ -s "$RUN_DIR/fmt/out.log" ]; then
                rc=1
            fi
            ;;
        lint)
            # Dead-code gate: staticcheck U1000 reports unused unexported
            # functions, types, fields and methods (test files included).
            # `deadcode` is deliberately NOT a gate: it exits 0 even when it
            # reports unreachable functions, and its RTA call graph treats
            # exported methods of reflectively-reachable types as live, so it
            # has both false positives and false negatives. Run it by hand (or
            # read the ci-logs/deadcode.log artifact) when the gate is green.
            MAIL_TEST_DIR="$RUN_DIR/lint" MAIL_GO_CIDFILE="$PWD/$RUN_DIR/lint/container.id" \
                timeout --kill-after=10s "$LIMIT" ./mammothmail-go.sh run honnef.co/go/tools/cmd/staticcheck@v0.8.2 -checks U1000 ./... >/dev/null 2>&1 || rc=$?
            if [ -f "$RUN_DIR/lint/container.id" ]; then
                if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then
                    docker rm -f "$(cat "$RUN_DIR/lint/container.id")" >/dev/null 2>&1 || true
                fi
                rm -f "$RUN_DIR/lint/container.id"
            fi
            ;;
        js)
            : >"$RUN_DIR/js/out.log"
            : >"$RUN_DIR/js/records.log"
            for script in connector-editor-check.cjs inbox-alias-save-check.cjs tusk-wizard-check.cjs dkim-toggle-check.cjs \
                receiver-settings-check.cjs copy-controls-check.cjs passkey-error-check.cjs \
                mailbox-nav-check.cjs empty-trash-check.cjs queue-popup-check.cjs \
                release-config-check.cjs feedback-check.cjs inbox-allow-tab-check.cjs bulk-selection-check.cjs microsoft-popup-check.cjs status-flag-check.cjs; do
                check_start=$(date +%s%3N)
                check_rc=0
                timeout --kill-after=10s "$LIMIT" node "tests/$script" >"$RUN_DIR/js/$script.log" 2>&1 || check_rc=$?
                [ "$check_rc" -eq 0 ] || rc=1
                cat "$RUN_DIR/js/$script.log" >>"$RUN_DIR/js/out.log"
                python3 "$REPORTER" check "tests/$script" "$check_rc" \
                    "$(( $(date +%s%3N) - check_start ))" "$RUN_DIR/js/$script.log" >>"$RUN_DIR/js/records.log"
            done
            echo "SUMMARY 16" >>"$RUN_DIR/js/records.log"
            ;;
        smoke)
            # Slow gated tests: the process-level receiver binary smoke.
            # MAIL_SMOKE=1 makes tests/support/smoke.Require run them
            # instead of skipping; it is passed through to the container by
            # mammothmail-go.sh.
            MAIL_SMOKE=1 MAIL_TEST_DIR="$RUN_DIR/smoke" MAIL_GO_CIDFILE="$PWD/$RUN_DIR/smoke/container.id" \
                timeout --kill-after=10s "$LIMIT" ./mammothmail-go.sh test -mod=readonly -race -count=1 -timeout=60s -json \
                "${TEST_ARGS[@]}" ./tests/unit/dialmx/receiver/ >/dev/null 2>&1 || rc=$?
            if [ -f "$RUN_DIR/smoke/container.id" ]; then
                if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then
                    docker rm -f "$(cat "$RUN_DIR/smoke/container.id")" >/dev/null 2>&1 || true
                fi
                rm -f "$RUN_DIR/smoke/container.id"
            fi
            cp "$RUN_DIR/smoke/out.log" "$RUN_DIR/smoke/raw.log"
            python3 "$REPORTER" go "$RUN_DIR/smoke/raw.log" "$rc" >"$RUN_DIR/smoke/records.log"
            ;;
    esac
    if [ "$t" != unit ] && [ "$t" != smoke ] && [ "$t" != js ]; then
        python3 "$REPORTER" check "$t" "$rc" \
            "$(awk "BEGIN {printf \"%.0f\", 1000 * ($(date +%s.%N) - $tier_start)}")" \
            "$RUN_DIR/$t/out.log" >"$RUN_DIR/$t/records.log"
        echo "SUMMARY 1" >>"$RUN_DIR/$t/records.log"
    fi
    tier_end=$(date +%s.%N)
    awk "BEGIN {printf \"%.1f\", $tier_end - $tier_start}" > "$RUN_DIR/$t/elapsed"
    echo "$rc" > "$RUN_DIR/$t/rc"
    rlog "$t end rc=$rc"
}

# run_lane <tier...>: tiers in one lane run in order.
run_lane() { local t; for t in "$@"; do run_tier "$t"; done; }

lane_a=(); lane_b=(); lane_c=()
for t in "${SELECTED[@]}"; do
    case "$t" in
        unit|smoke) lane_a+=("$t") ;;
        vet|lint)   lane_b+=("$t") ;;
        *)          lane_c+=("$t") ;;
    esac
done

if [ "$LANES" -le 1 ]; then
    run_lane "${SELECTED[@]}"
else
    pids=()
    for lane in a b c; do
        eval "arr=(\"\${lane_${lane}[@]:-}\")"
        [ -n "${arr[0]:-}" ] || continue
        run_lane "${arr[@]}" &
        pids+=($!)
    done
    for pid in "${pids[@]}"; do wait "$pid" || true; done
fi

overall_rc=0
pass_count=0
fail_count=0
error_count=0
skip_count=0
unreliable=0
printf 'tier\tstatus\tms\ttest\n' >"$RUN_DIR/tests.txt"
: >"$RUN_DIR/failures.txt"
: >"$RUN_DIR/raw.log"

for t in "${SELECTED[@]}"; do
    rc=$(cat "$RUN_DIR/$t/rc" 2>/dev/null || echo 1)
    TIER_RC[$t]=$rc
    TIER_ELAPSED[$t]=$(cat "$RUN_DIR/$t/elapsed" 2>/dev/null || echo 0.0)
    touch "$RUN_DIR/$t/out.log" "$RUN_DIR/$t/records.log"
    if [ "$t" = unit ] || [ "$t" = smoke ]; then
        expected=$(awk '/"Action":"run"/ || /"Action":"build-fail"/ {n++} END {print n+0}' "$RUN_DIR/$t/raw.log")
        if [ "$t" = unit ] && [ "$FILTER_NO_MATCH" -eq 1 ]; then
            expected=$((expected + 1))
        fi
    else
        expected=$(awk '$1 == "BEGIN" || ($1 == "TEST" && $2 == "CRASH") {n++} END {print n+0}' "$RUN_DIR/$t/records.log")
    fi
    read -r p f e sk bad < <(python3 "$REPORTER" report "$RUN_DIR" "$t" "$expected" "$rc" <"$RUN_DIR/$t/records.log")
    pass_count=$((pass_count + p))
    fail_count=$((fail_count + f))
    error_count=$((error_count + e))
    skip_count=$((skip_count + sk))
    if [ "$bad" -ne 0 ]; then unreliable=1; fi
    if [ "$rc" -ne 0 ] || [ "$bad" -ne 0 ]; then overall_rc=1; fi
    cat "$RUN_DIR/$t/tests.tsv" >>"$RUN_DIR/tests.txt"
    cat "$RUN_DIR/$t/failures.txt" >>"$RUN_DIR/failures.txt"
    printf '===== %s =====\n' "$t" >>"$RUN_DIR/raw.log"
    if [ -f "$RUN_DIR/$t/raw.log" ]; then
        cat "$RUN_DIR/$t/raw.log" >>"$RUN_DIR/raw.log"
    else
        cat "$RUN_DIR/$t/out.log" >>"$RUN_DIR/raw.log"
    fi
done

run_end=$(date +%s.%N)
total_elapsed=$(awk "BEGIN {printf \"%.1f\", $run_end - $run_start}")
overall_str=$([ "$overall_rc" -eq 0 ] && echo "PASS" || echo "FAIL")

# --- L3 full log ----------------------------------------------------------
ln -sf raw.log "$RUN_DIR/full.log"

{
    echo "[mammothmail tests] ${TS} — ${TIER_LABEL}"
    for t in "${SELECTED[@]}"; do
        rc=${TIER_RC[$t]}
        status=PASS
        [ "$rc" -eq 0 ] || status=FAIL
        printf "  %-8s %-4s %ss\n" "$t" "$status" "${TIER_ELAPSED[$t]}"
    done
    printf "  overall  %s     %ss   %s pass, %s fail, %s error, %s skip\n" \
        "$overall_str" "$total_elapsed" "$pass_count" "$fail_count" "$error_count" "$skip_count"
    if [ "$unreliable" -ne 0 ]; then echo "  COUNT MISMATCH — all counts unreliable"; fi
    head -n 3 "$RUN_DIR/failures.txt"
    echo "  detail: $RUN_DIR/ (read failures.txt first)"
} | tee "$RUN_DIR/summary.txt"

{
    echo "Timings — ${TS} ${TIER_LABEL}"
    for t in "${SELECTED[@]}"; do printf '%-8s %ss\n' "$t" "${TIER_ELAPSED[$t]}"; done
    printf 'total    %ss\n\n' "$total_elapsed"
    echo 'Tests sorted by elapsed milliseconds'
    tail -n +2 "$RUN_DIR/tests.txt" | sort -k3,3nr
} >"$RUN_DIR/timings.txt"

# --- latest pointer + durable history -------------------------------------
ln -sfn "runs/${TS}-${TIER_LABEL}" "$LATEST_LINK"

if [ ! -f "$HISTORY" ]; then
    printf 'timestamp\tsha\tbranch\tstate\ttiers\toverall\telapsed_s\trun_dir\n' > "$HISTORY"
fi
printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
    "$TS" "$git_sha" "$git_branch" "$git_dirty" "$TIER_LABEL" "$overall_str" "$total_elapsed" "$RUN_DIR" \
    >> "$HISTORY"

exit "$overall_rc"
