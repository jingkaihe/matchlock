#!/usr/bin/env bash
#
# linux-crosscompile-gate.sh - prove the whole module still builds and vets for
# the Linux targets the project supports.
#
# A darwin development host never typechecks files tagged //go:build linux, so
# a Linux-only compile break (for example an undefined symbol in
# pkg/sandbox/sandbox_linux.go) can otherwise land while the darwin build, vet
# and test gates stay green. This gate cross-compiles both supported Linux
# architectures, vets the platform-tagged test surface, and compiles the
# acceptance test binary.
#
# Usage:
#   scripts/linux-crosscompile-gate.sh            # full gate
#   scripts/linux-crosscompile-gate.sh --self-test
#
# The --self-test mode exercises the reporting and exit-status helpers with
# fixtures and never invokes the Go toolchain, so it is safe on any host.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# print_result <label> <exit-status> - one clear OK/FAIL line per gate step.
print_result() {
	local label="$1"
	local rc="$2"
	if [ "$rc" -eq 0 ]; then
		printf 'OK   %s\n' "$label"
	else
		printf 'FAIL %s\n' "$label"
	fi
	return 0
}

# run_step <label> <command...> - run one command, print its output and the
# real exit status (never a pipeline's status), and return that status.
run_step() {
	local label="$1"
	shift
	local out rc
	echo "=== $label ==="
	out="$("$@" 2>&1)"
	rc=$?
	if [ -n "$out" ]; then
		printf '%s\n' "$out"
	fi
	print_result "$label" "$rc"
	return "$rc"
}

# gate_summary <fail-flag> - print the final line and return non-zero on any
# failed step.
gate_summary() {
	local fail="$1"
	if [ "$fail" -eq 0 ]; then
		echo "=== linux cross-compile gate: PASS ==="
		return 0
	fi
	echo "=== linux cross-compile gate: FAIL ==="
	return 1
}

self_test() {
	local rc=0 got step_rc

	got="$(print_result "fixture-ok" 0)"
	[ "$got" = "OK   fixture-ok" ] || {
		echo "self-test: print_result OK fixture failed: $got" >&2
		rc=1
	}
	got="$(print_result "fixture-fail" 1)"
	[ "$got" = "FAIL fixture-fail" ] || {
		echo "self-test: print_result FAIL fixture failed: $got" >&2
		rc=1
	}

	got="$(run_step "fixture-ok" true 2>&1)"
	step_rc=$?
	if [ "$step_rc" -ne 0 ]; then
		echo "self-test: run_step success fixture returned $step_rc" >&2
		rc=1
	fi
	printf '%s\n' "$got" | grep -qx 'OK   fixture-ok' || {
		echo "self-test: run_step success fixture did not report OK" >&2
		rc=1
	}

	got="$(run_step "fixture-fail" false 2>&1)"
	step_rc=$?
	if [ "$step_rc" -eq 0 ]; then
		echo "self-test: run_step failure fixture returned 0" >&2
		rc=1
	fi
	printf '%s\n' "$got" | grep -qx 'FAIL fixture-fail' || {
		echo "self-test: run_step failure fixture did not report FAIL" >&2
		rc=1
	}

	got="$(gate_summary 0)"
	step_rc=$?
	if [ "$step_rc" -ne 0 ]; then
		echo "self-test: gate_summary PASS returned $step_rc" >&2
		rc=1
	fi
	[ "$got" = "=== linux cross-compile gate: PASS ===" ] || {
		echo "self-test: gate_summary PASS line was: $got" >&2
		rc=1
	}

	got="$(gate_summary 1)"
	step_rc=$?
	if [ "$step_rc" -eq 0 ]; then
		echo "self-test: gate_summary FAIL returned 0" >&2
		rc=1
	fi
	[ "$got" = "=== linux cross-compile gate: FAIL ===" ] || {
		echo "self-test: gate_summary FAIL line was: $got" >&2
		rc=1
	}

	if [ "$rc" -eq 0 ]; then
		echo "self-test: OK"
	fi
	return "$rc"
}

if [ "${1:-}" = "--self-test" ]; then
	self_test
	exit $?
fi

cd "$REPO_ROOT" || exit 1

fail=0

run_step "linux/amd64 build (CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...)" \
	env CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./... || fail=1
run_step "linux/arm64 build (CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./...)" \
	env CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./... || fail=1
run_step "linux/amd64 vet (CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go vet ./...)" \
	env CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go vet ./... || fail=1
run_step "linux/amd64 acceptance test compile (go test -tags acceptance -c ./tests/acceptance/)" \
	env CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -tags acceptance -c -o /dev/null ./tests/acceptance/ || fail=1

gate_summary "$fail"
exit "$fail"
