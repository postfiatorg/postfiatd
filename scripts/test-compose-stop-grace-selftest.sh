#!/usr/bin/env bash
# Offline self-test for scripts/test-compose-stop-grace.sh. No Docker daemon is
# used: a stub `docker` prints a synthetic `compose config --format json`, and
# each case runs the checker with PATH limited to a directory of chosen tools,
# so a missing tool can be simulated.
#
# Usage: scripts/test-compose-stop-grace-selftest.sh [checker]
#   checker defaults to scripts/test-compose-stop-grace.sh next to this file.
# Env:   TMPDIR must allow executing files (stubs are run from it).
# Exit:  0 every case matched its expected exit code, 1 otherwise, 2 setup error
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
checker="${1:-$here/test-compose-stop-grace.sh}"
for tool in awk bash dirname jq mktemp; do
    if ! command -v "$tool" >/dev/null 2>&1; then
        echo "ERROR: $tool not found" >&2
        exit 2
    fi
done
if [ ! -f "$checker" ]; then
    echo "ERROR: checker $checker not found" >&2
    exit 2
fi

work="$(mktemp -d)" || exit 2
trap 'rm -rf "$work"' EXIT
compose="$work/compose.yml"
: >"$compose"

# Stub docker: `docker compose version` succeeds; `docker compose ... config`
# prints a render whose postfiatd stop_grace_period is $STUB_GRACE (unset key
# when STUB_GRACE is empty). The shebang is absolute: cases run with a PATH
# that has no `env`.
bash_bin="$(command -v bash)"
printf '#!%s\n' "$bash_bin" >"$work/docker"
cat >>"$work/docker" <<'STUB'
[ "${1:-}" = compose ] || exit 1
case " $* " in
    *" version "*) echo "Docker Compose version v2-stub"; exit 0 ;;
    *" config "*)
        if [ -n "${STUB_GRACE:-}" ]; then
            printf '{"services":{"postfiatd":{"stop_grace_period":"%s"}}}\n' "$STUB_GRACE"
        else
            printf '{"services":{"postfiatd":{}}}\n'
        fi
        exit 0 ;;
esac
exit 1
STUB
chmod 755 "$work/docker"
if ! "$work/docker" compose version >/dev/null 2>&1; then
    echo "ERROR: cannot execute stubs in $work (noexec TMPDIR?)" >&2
    exit 2
fi

# make_bin NAME TOOL... : directory with links to the real TOOLs plus the stub.
make_bin() {
    local dir="$work/bin-$1" t
    shift
    mkdir -p "$dir"
    for t in "$@"; do
        if [ "$t" = docker ]; then
            ln -s "$work/docker" "$dir/docker"
        else
            ln -s "$(command -v "$t")" "$dir/$t"
        fi
    done
    printf '%s\n' "$dir"
}

all="$(make_bin all awk dirname docker jq)"
no_awk="$(make_bin no-awk dirname docker jq)"
no_jq="$(make_bin no-jq awk dirname docker)"
no_dirname="$(make_bin no-dirname awk docker jq)"
no_docker="$(make_bin no-docker awk dirname jq)"

fails=0
# case NAME EXPECTED_EXIT PATH_DIR STUB_GRACE [stderr substring]
run_case() {
    local name="$1" want="$2" dir="$3" grace="$4" needle="${5:-}" rc out err
    out="$(PATH="$dir" STUB_GRACE="$grace" "$bash_bin" "$checker" "$compose" 2>"$work/err")"
    rc=$?
    err="$(cat "$work/err")"
    if [ "$rc" -ne "$want" ]; then
        echo "FAIL $name: exit $rc, want $want | stdout: ${out//$'\n'/ / } | stderr: ${err//$'\n'/ / }"
        fails=$((fails + 1))
        return
    fi
    if [ -n "$needle" ] && [[ "$err" != *"$needle"* ]]; then
        echo "FAIL $name: exit $rc as expected but stderr lacks '$needle' | stderr: ${err//$'\n'/ / }"
        fails=$((fails + 1))
        return
    fi
    echo "ok   $name: exit $rc"
}

run_case "valid 1m0s, all tools"            0 "$all"        1m0s
run_case "exactly 60s"                      0 "$all"        60s
run_case "59.999s below minimum"            1 "$all"        59.999s
run_case "key unset"                        1 "$all"        ""
run_case "invalid duration"                 1 "$all"        60x
run_case "valid 60s, awk missing"           2 "$no_awk"     60s "ERROR: awk not found"
run_case "valid 60s, jq missing"            2 "$no_jq"      60s "ERROR: jq not found"
run_case "valid 60s, dirname missing"       2 "$no_dirname" 60s "ERROR: dirname not found"
run_case "valid 60s, docker missing"        2 "$no_docker"  60s "ERROR: docker not found"

echo "RESULT: $fails failure(s)"
[ "$fails" -eq 0 ]
