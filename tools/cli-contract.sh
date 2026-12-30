#!/usr/bin/env bash
# tools/cli-contract.sh — print the CLI's machine contract as it actually is.
#
# Every terminal outcome toktape can produce, driven against the real binary:
# the invocation, the exit code it returned, and the "code" its -o json error
# object carried. This is what had to be done by hand to find TTP-71's five
# gaps (a failure that printed nothing on stdout under -o json, exit codes
# documented nowhere), so it is a tool rather than a transcript.
#
# It reaches no server: the unreachable and publish rows point at a port that
# was bound, read and closed (and refused a connection to prove it), and the
# streams rows at a stub served from this script.
#
# It is a gate (recgap4, 2026-12-06): every row names the exit code the table
# in `toktape --help` gives its outcome, and the script exits non-zero when a
# row returns another, or when a row that asked for -o json and failed carries
# no error object named for that code (the TTP-71 hole). The summary line says
# how many rows were checked.
#
# Usage:
#   tools/cli-contract.sh                # builds a fresh binary into a tmpdir
#   TOKTAPE=/path/to/toktape tools/cli-contract.sh
set -uo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
# Stubs are signalled by the pids captured when they were spawned, never by a
# pattern; an early exit leaves none behind.
pids=()
cleanup() {
	if [[ ${#pids[@]} -gt 0 ]]; then
		kill "${pids[@]}" 2>/dev/null
		{ wait "${pids[@]}"; } 2>/dev/null
	fi
	rm -rf "$work"
}
trap cleanup EXIT

if [[ -z ${TOKTAPE:-} ]]; then
	TOKTAPE="$work/toktape"
	echo "building $TOKTAPE" >&2
	(cd "$root" && go build -o "$TOKTAPE" ./cmd/toktape) || exit 1
fi

runs="$work/runs"
mkdir -p "$runs"

# A port with nothing behind it, proven: bind a listener on port 0, take the
# port it got, close it, and connect to it. Only a refused connection counts, so
# a port something else grabbed in between is not used.
closed_port() {
	python3 - <<'PY'
import socket, sys
for _ in range(20):
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    c = socket.socket()
    c.settimeout(2)
    try:
        c.connect(("127.0.0.1", port))
    except ConnectionRefusedError:
        print(port)
        sys.exit(0)
    except OSError:
        pass
    finally:
        c.close()
sys.exit(1)
PY
}
dead_port=$(closed_port) || {
	echo "cli-contract: no closed port to point the dead-server rows at" >&2
	exit 1
}
dead="http://127.0.0.1:$dead_port"

# The exit table, by code: the name an -o json error object carries as "code".
names=(ok usage unreachable streams unavailable publish interrupted)
rows=0
bad=0
mismatch() {
	echo "cli-contract: MISMATCH: $1: $2" >&2
	bad=$((bad + 1))
}

printf '%-62s %5s %4s %-13s %s\n' INVOCATION EXIT WANT JSON-CODE STDOUT
printf '%-62s %5s %4s %-13s %s\n' "$(printf '%.0s-' {1..62})" ----- ---- ------------- ------

# emit prints one row and checks it: the exit code against the table's, and,
# when -o json was asked and the run failed, the error object's code against the
# name that exit code has.
#   emit LABEL RC WANT_RC JSON_CODE WANTS_JSON SHAPE
emit() {
	local label=$1 rc=$2 want=$3 code=$4 wants_json=$5 shape=$6
	rows=$((rows + 1))
	printf '%-62s %5d %4d %-13s %s\n' "$label" "$rc" "$want" "${code:-?}" "$shape"
	if [[ $rc != "$want" ]]; then
		mismatch "$label" "exit $rc, the table says $want (${names[$want]:-?})"
	elif [[ $wants_json == yes && $rc != 0 && $code != "${names[$rc]:-?}" ]]; then
		mismatch "$label" "exit $rc asked for -o json and the error object's code is '${code:-?}', want '${names[$rc]:-?}'"
	fi
}

# row LABEL WANT_RC ARGS...: run the binary and emit the result.
row() {
	local label=$1 want=$2
	shift 2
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
	emit "$label" "$rc" "$want" "$code" "$wants_json" "$shape"
}

row "version"                         0 version
row "help agents"                     0 help agents
row "help nosuchtopic -o json"         1 help nosuchtopic -o json
row "<unknown verb> -o json"           1 frobnicate -o json
row "--nosuchflag -o json"             1 --nosuchflag -o json
row "--wait 0 --url <dead> -o json"    2 --url "$dead" --wait 0 --out "$runs" -o json
row "--endpoint bogus -o json"         1 --endpoint bogus -o json
row "--think-budget -1 -o json"        1 --think-budget -1 -o json
row "--ram-gbs 0 -o json"              1 --ram-gbs 0 -o json
row "card <missing> -o json"           1 card "$work/nope.tape" -o json
row "log --tsv -o json"                1 log --out "$runs" --tsv -o json
row "render <missing>"                1 render "$work/nope.tape"
row "agent --list"                    0 agent --list
row "agent --trials 0 -o json"        1 agent --trials 0 -o json
row "agent --tasks <unknown> -o json" 1 agent --tasks nosuch -o json
row "agent --table <one tape> -o json" 1 agent --table "$work/nope.tape" -o json
row "agent --url <dead> -o json"      2 agent --url "$dead" --out "$runs" -o json
row "eval --url <dead> -o json"       2 eval --url "$dead" --out "$runs" -o json
row "eval --paired <missing> -o json" 1 eval --paired "$work/nope.tape" "$work/nope2.tape" -o json
row "eval --table <one tape> -o json" 1 eval --table "$work/nope.tape" -o json
for verb in eval agent; do
	row "$verb --api-key-env <unset> -o json" 1 "$verb" --url "$dead" --api-key-env TOKTAPE_CONTRACT_UNSET --out "$runs" -o json
done
row "check --api-key-env <unset>"     1 check --url "$dead" --api-key-env TOKTAPE_CONTRACT_UNSET --out "$runs"

# exits 3, 4 and 5 (recgap3, 2026-12-06): each needs a condition the rows above
# cannot make, so each gets it here. A llama-server stub stands in for the
# server — it answers /props and /slots and either streams eight tokens and its
# stop word ("ok") or refuses every generation request with a 500 ("broken").
# HOME is the work directory, so a run, a render or a publish reads and writes
# nothing of this machine's (publish keeps "you have seen the warning" in the
# config under HOME).
mkdir -p "$work/home" "$work/ok-runs" "$work/broken-runs"
cat >"$work/stub.py" <<'STUB_PY'
import http.server, json, sys
mode, port_file = sys.argv[1:3]
PROPS = {"model_path": "/models/stub.gguf", "build_info": "b1-stub", "chat_template": "chatml",
         "total_slots": 1, "default_generation_settings": {"n_ctx": 4096}}
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass
    def reply(self, body):
        data = json.dumps(body).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Server", "llama.cpp")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
    def do_GET(self):
        if self.path.startswith("/props"):
            self.reply(PROPS)
        elif self.path.startswith("/slots"):
            self.reply([{"id": 0, "is_processing": True, "n_ctx": 4096, "n_past": 12}])
        else:
            self.send_error(404)
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if self.path.startswith("/apply-template"):
            return self.reply({"prompt": "hi"})
        if not self.path.startswith("/v1/chat/completions"):
            return self.send_error(404)  # the prefill probe's /completion: not served, so skipped
        if mode == "broken":
            return self.send_error(500, "stub: every stream refused")
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for j in range(8):
            n, ms = j + 1, (j + 1) * 15.0
            chunk = {"choices": [{"index": 0, "delta": {"content": " t%d" % j}}],
                     "timings": {"prompt_n": 12, "prompt_ms": 40.0, "prompt_per_second": 300.0,
                                 "predicted_n": n, "predicted_ms": ms, "predicted_per_second": n / (ms / 1000)}}
            self.wfile.write(("data: %s\n\n" % json.dumps(chunk)).encode())
        self.wfile.write(b'data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\ndata: [DONE]\n\n')
srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
srv.daemon_threads = True
open(port_file, "w").write(str(srv.server_address[1]))
srv.serve_forever()
STUB_PY
python3 "$work/stub.py" ok "$work/ok.port" &
pids+=($!)
python3 "$work/stub.py" broken "$work/broken.port" &
pids+=($!)
for _ in $(seq 1 50); do [[ -s $work/ok.port && -s $work/broken.port ]] && break; sleep 0.1; done
ok="http://127.0.0.1:$(cat "$work/ok.port")"
broken="http://127.0.0.1:$(cat "$work/broken.port")"

# 3 streams: the server answered /props and every stream it was sent was refused.
HOME="$work/home" row "--url <stub: every stream refused> -o json" 3 --url "$broken" --n-predict 8 --out "$work/broken-runs" -o json

# One good run for the next two rows to use.
HOME="$work/home" "$TOKTAPE" --url "$ok" --n-predict 8 --out "$work/ok-runs" >/dev/null 2>"$work/ok.err"
tape=$(ls "$work"/ok-runs/*.toktape 2>/dev/null | head -n 1)
if [[ -z $tape ]]; then
	echo "cli-contract: the good stub recorded no tape, so rows 4 and 5 have none to use:" >&2
	cat "$work/ok.err" >&2
fi

# 4 unavailable: the tape renders, and the encoder it needs is not on this
# machine. The binary runs with an empty PATH through a wrapper, so the row's
# own head and tr keep theirs.
cat >"$work/no-ffmpeg" <<WRAP_SH
#!/bin/sh
PATH=/var/empty exec "$TOKTAPE" "\$@"
WRAP_SH
chmod +x "$work/no-ffmpeg"
TOKTAPE="$work/no-ffmpeg" HOME="$work/home" row "render <tape> --mp4, ffmpeg not on PATH" 4 render "$tape" --mp4 "$work/x.mp4"

# 4 unavailable: with no container tool and no unshare on the PATH there is no
# sandbox, and the agent suite is refused before a request goes out.
TOKTAPE="$work/no-ffmpeg" HOME="$work/home" row "agent, no sandbox on PATH -o json" 4 agent --url "$ok" --max-tokens 64 --out "$runs" -o json

# 5 publish: the tape is fine and the service it goes to does not answer. --yes
# answers the first-publish warning, --url names a port nothing listens on.
HOME="$work/home" row "publish <tape> --url <dead> --yes -o json" 5 publish "$tape" --url "$dead" --yes -o json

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
emit "SIGTERM while waiting on a server -o json" "$rc" 6 "$code" yes "$(head -c 40 "$work/sig.out" | tr '\n' ' ')"

# exit 6 from a broken pipe (recgap2, 2026-12-06): an ssh with no pty that drops
# leaves the run's stdout and stderr with no reader, and the next progress line
# fails with EPIPE. A stub that streams a few tokens and holds stands in for the
# server; the driver starts the binary with both streams on pipes, waits until
# the tokens have arrived, closes the read ends and reports the exit status
# (-N is a signal status: the broken pipe killed the process). HOME is the work
# directory, so the run reads and writes nothing of this machine's.
mkdir -p "$work/home" "$work/pipe-runs"
pipe=$(HOME="$work/home" python3 - "$TOKTAPE" "$work/pipe-runs" <<'PY'
import glob, http.server, json, os, subprocess, sys, threading, time
toktape, out = sys.argv[1:3]
delivered = threading.Event()
PROPS = {"model_path": "/models/stub.gguf", "build_info": "b1-stub", "chat_template": "chatml",
         "total_slots": 1, "default_generation_settings": {"n_ctx": 4096}}
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass
    def reply(self, body):
        data = json.dumps(body).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Server", "llama.cpp")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
    def do_GET(self):
        if self.path.startswith("/props"):
            self.reply(PROPS)
        elif self.path.startswith("/slots"):
            self.reply([{"id": 0, "is_processing": True, "n_ctx": 4096, "n_past": 12}])
        else:
            self.send_error(404)
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if self.path.startswith("/apply-template"):
            return self.reply({"prompt": "hi"})
        if not self.path.startswith("/v1/chat/completions"):
            return self.send_error(404)  # the prefill probe's /completion: not served, so skipped
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        try:
            for j in range(8):
                n, ms = j + 1, (j + 1) * 15.0
                chunk = {"choices": [{"index": 0, "delta": {"content": " t%d" % j}}],
                         "timings": {"prompt_n": 12, "prompt_ms": 40.0, "prompt_per_second": 300.0,
                                     "predicted_n": n, "predicted_ms": ms, "predicted_per_second": n / (ms / 1000)}}
                self.wfile.write(("data: %s\n\n" % json.dumps(chunk)).encode())
                self.wfile.flush()
                time.sleep(0.015)
            time.sleep(0.3)
            delivered.set()
            time.sleep(60)
        except OSError:
            pass
srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
srv.daemon_threads = True
threading.Thread(target=srv.serve_forever, daemon=True).start()
p = subprocess.Popen([toktape, "--url", "http://127.0.0.1:%d" % srv.server_address[1], "--wait", "0", "--out", out],
                     stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
if not delivered.wait(30):
    p.kill()
    print("-9 stub-never-delivered")
    raise SystemExit
p.stdout.close()
p.stderr.close()
try:
    rc = p.wait(30)
except subprocess.TimeoutExpired:
    p.kill()
    rc = -9
print(rc, "tape-kept" if glob.glob(os.path.join(out, "*.toktape")) else "no-tape")
PY
)
read -r pipe_rc pipe_tape <<<"$pipe"
emit "stdout+stderr reader closes mid-run" "${pipe_rc:--1}" 6 "n/a" no "(closed; ${pipe_tape:-?})"
[[ ${pipe_tape:-} == tape-kept ]] || mismatch "stdout+stderr reader closes mid-run" "the run kept '${pipe_tape:-?}', want the tape of the streams it had"

echo
echo "contract: $rows rows checked, $bad mismatched"

cat <<'EOF'

Reading it
  exit 0 ok · 1 usage · 2 unreachable · 3 streams · 4 unavailable
       · 5 publish · 6 interrupted
  A non-zero row whose json-code is "-" asked for JSON and got none: that is
  the TTP-71 bug. A row whose json-code is "not-json" is worse. WANT is the
  code the table gives the row's outcome; a row that differs, or an -o json
  failure whose code is not its exit code's name, makes the script exit 1.
  exit 3 (streams) is a server that answers /props and refuses every stream,
  exit 4 (unavailable) a render --mp4 on a machine with no ffmpeg on PATH, and
  exit 5 (publish) an upload to a service that does not answer: each has its
  row above, from a stub or a wrapper this script makes, and
  cmd/toktape/agent_test.go's TestEveryExitCodeIsReachable fakes the first two.
  A service that answers and refuses the upload (cmd/toktape/query_test.go) is
  the other way into 5. exit 6 (interrupted) needs a signal sent to a run in
  flight: cmd/toktape/evalsig_test.go (eval) and cmd/toktape/recsig_test.go
  (a recording, SIGTERM / SIGINT / SIGHUP) send real ones. The last row is the
  other way into 6, a stdout and stderr nobody reads any more (an ssh with no
  pty that dropped): cmd/toktape/recpipe_test.go has its twins, and a row that
  shows a negative exit there means the broken pipe killed the process.
EOF
[[ $bad -eq 0 ]]
