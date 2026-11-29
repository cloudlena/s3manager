#!/usr/bin/env bash
# Runs the emulator tests against a throw-away AWS Emulator.
#
# The emulator is looked up on PATH, or in $AWS_EMULATOR_BIN. It listens on a
# free port with request authentication and telemetry off, and is stopped when
# the tests are done.
set -euo pipefail

bin="${AWS_EMULATOR_BIN:-aws-emulator}"
if ! command -v "$bin" >/dev/null 2>&1; then
	echo "aws-emulator not found. Install it (https://github.com/aws/aws-emulator) or set AWS_EMULATOR_BIN." >&2
	exit 1
fi

workdir="$(mktemp -d)"
log="$workdir/emulator.log"
pid=""
cleanup() {
	if [ -n "$pid" ]; then
		kill "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
	fi
	rm -rf "$workdir"
}
trap cleanup EXIT

# The emulator keeps its files in $HOME/.aws/emulator, so a private home keeps
# runs from touching the user's own.
HOME="$workdir" "$bin" --port 0 --auth off --telemetry off >"$log" 2>&1 &
pid=$!

# The startup line is JSON and names the endpoint the emulator picked.
endpoint=""
for _ in $(seq 1 100); do
	endpoint="$(grep -o '"endpoint_url":"[^"]*"' "$log" | head -n 1 | cut -d'"' -f4 || true)"
	[ -n "$endpoint" ] && break
	if ! kill -0 "$pid" 2>/dev/null; then
		echo "aws-emulator exited early:" >&2
		cat "$log" >&2
		exit 1
	fi
	sleep 0.1
done
if [ -z "$endpoint" ]; then
	echo "aws-emulator did not report an endpoint:" >&2
	cat "$log" >&2
	exit 1
fi

S3MANAGER_EMULATOR_ENDPOINT="$endpoint" go test -tags emulator -race -count=1 -run TestEmulator "$@" ./internal/app/s3manager/
