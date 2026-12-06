#!/usr/bin/env bash
# tools/cli-contract.sh — print the CLI's machine contract as it actually is.
#
# Every terminal outcome toktape can produce, driven against the real binary:
# the invocation, the exit code it returned, and the "code" its -o json error
# object carried. This is what had to be done by hand to find TTP-71's five
# gaps (a failure that printed nothing on stdout under -o json, exit codes
# documented nowhere), so it is a tool rather than a transcript.
#
# It reaches no server: the unreachable and streams rows point at a port
# nothing listens on and at a stub served from this script.
#
# Usage:
#   tools/cli-contract.sh                # builds a fresh binary into a tmpdir
#   TOKTAPE=/path/to/toktape tools/cli-contract.sh
#
# Read it as: anything under "exit" that is not in `toktape --help`'s exit-code
# table, or any row whose json-code is "-" while -o json was asked for, is a
# hole in the contract.
set -uo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

if [[ -z ${TOKTAPE:-} ]]; then
	TOKTAPE="$work/toktape"
	echo "building $TOKTAPE" >&2
	(cd "$root" && go build -o "$TOKTAPE" ./cmd/toktape) || exit 1
fi

runs="$work/runs"
mkdir -p "$runs"

# A port with nothing behind it. Port 1 is never a llama-server.
dead="http://127.0.0.1:1"

printf '%-62s %5s %-13s %s\n' INVOCATION EXIT JSON-CODE STDOUT
printf '%-62s %5s %-13s %s\n' "$(printf '%.0s-' {1..62})" ----- ------------- ------

row() {
	local label=$1
	shift
	local out rc code shape wants_json=no
	local prev=
	for a in "$@"; do
		[[ $prev == -o && $a == json ]] && wants_json=yes
		prev=$a
	done
	out=$("$TOKTAPE" "$@" 2>"$work/err")
	rc=$?
	if [[ $wants_json == no ]]; then
		code="n/a"
		shape="$(printf '%s' "$out" | head -c 40 | tr '\n' ' ')"
		[[ -z $out ]] && shape="(empty)"
	elif [[ -n $out ]]; then
		code=$(printf '%s' "$out" | python3 -c \
			'import json,sys
try:
    o=json.load(sys.stdin)
except Exception:
    print("not-json"); raise SystemExit
print(o.get("error",{}).get("code","-") if isinstance(o,dict) else "not-object")' 2>/dev/null)
		shape="$(printf '%s' "$out" | head -c 40 | tr '\n' ' ')"
	else
		code="-"
		shape="(empty)"
	fi
	printf '%-62s %5d %-13s %s\n' "$label" "$rc" "${code:-?}" "$shape"
}

row "version"                         version
row "help agents"                     help agents
row "help nosuchtopic -o json"         help nosuchtopic -o json
row "<unknown verb> -o json"           frobnicate -o json
row "--nosuchflag -o json"             --nosuchflag -o json
row "--wait 0 --url <dead> -o json"    --url "$dead" --wait 0 --out "$runs" -o json
row "--endpoint bogus -o json"         --endpoint bogus -o json
row "--think-budget -1 -o json"        --think-budget -1 -o json
row "--ram-gbs 0 -o json"              --ram-gbs 0 -o json
row "card <missing> -o json"           card "$work/nope.tape" -o json
row "log --tsv -o json"                log --out "$runs" --tsv -o json
row "render <missing>"                render "$work/nope.tape"

# exit 6 needs a run in flight when the signal arrives: a stub that takes the
# connection and never answers, and a SIGTERM to the binary once it is
# waiting on it. Only pids captured at spawn are waited on or signalled.
python3 - "$work/port" "$work/hit" <<'PY' &
import http.server, sys, time
port_file, hit_file = sys.argv[1:3]
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        open(hit_file, "w").close()
        time.sleep(60)
    def log_message(self, *a):
        pass
srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
srv.daemon_threads = True
open(port_file, "w").write(str(srv.server_address[1]))
srv.serve_forever()
PY
stub=$!
for _ in $(seq 1 50); do [[ -s $work/port ]] && break; sleep 0.1; done
"$TOKTAPE" --url "http://127.0.0.1:$(cat "$work/port")" --wait 0 --out "$runs" -o json >"$work/sig.out" 2>"$work/sig.err" &
run=$!
for _ in $(seq 1 100); do [[ -e $work/hit ]] && break; sleep 0.1; done
kill -TERM "$run" 2>/dev/null
wait "$run"
rc=$?
kill "$stub" 2>/dev/null
wait "$stub" 2>/dev/null
code=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("error",{}).get("code","-"))' "$work/sig.out" 2>/dev/null)
printf '%-62s %5d %-13s %s\n' "SIGTERM while waiting on a server -o json" "$rc" "${code:-?}" "$(head -c 40 "$work/sig.out" | tr '\n' ' ')"

cat <<'EOF'

Reading it
  exit 0 ok · 1 usage · 2 unreachable · 3 streams · 4 unavailable
       · 5 publish · 6 interrupted
  A non-zero row whose json-code is "-" asked for JSON and got none: that is
  the TTP-71 bug. A row whose json-code is "not-json" is worse.
  exit 3 (streams) and exit 4 (unavailable) need a server that answers and a
  box without ffmpeg; both are covered by cmd/toktape/agent_test.go's
  TestEveryExitCodeIsReachable, which fakes them.
  exit 5 (publish) needs a service that refuses the upload (cmd/toktape/
  query_test.go). exit 6 (interrupted) needs a signal sent to a run in
  flight: cmd/toktape/evalsig_test.go (eval) and cmd/toktape/recsig_test.go
  (a recording, SIGTERM / SIGINT / SIGHUP) send real ones.
EOF
