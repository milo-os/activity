#!/usr/bin/env bash
# Runs migrations/migrate.sh against a stubbed clickhouse-client and checks how
# it treats migration state: a failed state read must stop the run before any
# migration is applied, and only a database with no tables bootstraps from 001.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
stub_dir="${repo_root}/test/migrations"
fixtures="${stub_dir}/fixtures"
scratch_dir="$(mktemp -d)"
trap 'rm -rf "${scratch_dir}"' EXIT

failures=0
case_num=0
state=""
status=0

new_case() {
    case_num=$((case_num + 1))
    state="${scratch_dir}/case-${case_num}"
    mkdir -p "${state}"
    touch "${state}/tables" "${state}/applied" "${state}/ran"
    echo "--- $1"
}

seed_applied() {
    local version
    for version in "$@"; do echo "${version}" >> "${state}/applied"; done
    printf '%s\n' schema_migrations audit_logs k8s_events >> "${state}/tables"
}

fail_on() {
    echo "$1" > "${state}/fail"
    echo "${2:-1}" > "${state}/fail_nth"
    rm -f "${state}/fail_seen"
}

run_migrate() {
    status=0
    PATH="${stub_dir}:${PATH}" \
        STUB_STATE="${state}" \
        MIGRATIONS_DIR="${fixtures}" \
        CLICKHOUSE_DATABASE=audit \
        EXPECTED_REPLICAS=1 \
        bash "${repo_root}/migrations/migrate.sh" > "${state}/out" 2> "${state}/err" || status=$?
}

fail() {
    echo "FAIL: $1"
    echo "  exit status: ${status}"
    echo "  migrations run: $(tr '\n' ' ' < "${state}/ran")"
    echo "  recorded versions: $(tr '\n' ' ' < "${state}/applied")"
    sed 's/^/  stderr: /' "${state}/err"
    failures=$((failures + 1))
}

expect_status() {
    if [ "$1" = "zero" ] && [ "${status}" -ne 0 ]; then fail "expected success"; return; fi
    if [ "$1" = "nonzero" ] && [ "${status}" -eq 0 ]; then fail "expected a non-zero exit"; return; fi
}

expect_ran() {
    local want got
    want="$(printf '%s\n' "$@" | grep . || true)"
    got="$(cat "${state}/ran")"
    if [ "${got}" != "${want}" ]; then
        fail "expected migrations run [$(echo ${want})], got [$(echo ${got})]"
    fi
}

expect_stderr() {
    if ! grep -q -- "$1" "${state}/err"; then
        fail "expected stderr to contain: $1"
    fi
}

new_case "fresh database bootstraps from 001"
run_migrate
expect_status zero
expect_ran "-- 001_initial_schema" "-- 002_recreate_activities" "-- 003_recreate_k8s_events"

new_case "applied migrations are skipped"
seed_applied 1 2 3
run_migrate
expect_status zero
expect_ran

new_case "only pending migrations run"
seed_applied 1 2
run_migrate
expect_status zero
expect_ran "-- 003_recreate_k8s_events"

new_case "failed applied-version read stops before applying anything"
seed_applied 1 2
fail_on "WHERE version = "
run_migrate
expect_status nonzero
expect_ran
expect_stderr "Connection reset by peer"

new_case "failed state-table lookup stops before applying anything"
seed_applied 1 2
fail_on "name = 'schema_migrations'"
run_migrate
expect_status nonzero
expect_ran
expect_stderr "Connection reset by peer"

new_case "failed state-table lookup on a later migration stops the run"
seed_applied 1 2
fail_on "name = 'schema_migrations'" 3
run_migrate
expect_status nonzero
expect_ran
expect_stderr "Connection reset by peer"

new_case "transient error on a later migration does not re-run an earlier one"
seed_applied 1 2
fail_on "WHERE version = 2"
run_migrate
expect_status nonzero
expect_ran
rm -f "${state}/fail"
run_migrate
expect_status zero
expect_ran "-- 003_recreate_k8s_events"

new_case "missing state table next to existing tables is refused"
printf '%s\n' audit_logs k8s_events activities > "${state}/tables"
run_migrate
expect_status nonzero
expect_ran

new_case "failure to record a migration stops the run"
seed_applied 1
fail_on "INSERT INTO audit.schema_migrations"
run_migrate
expect_status nonzero
expect_ran "-- 002_recreate_activities"

echo
if [ "${failures}" -gt 0 ]; then
    echo "${failures} check(s) failed in ${case_num} cases"
    exit 1
fi
echo "All ${case_num} migrate.sh cases passed"
