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
HOME="$work/home" row "--url <stub: every stream refused> -o json" --url "$broken" --n-predict 8 --out "$work/broken-runs" -o json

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
TOKTAPE="$work/no-ffmpeg" HOME="$work/home" row "render <tape> --mp4, ffmpeg not on PATH" render "$tape" --mp4 "$work/x.mp4"

# 5 publish: the tape is fine and the service it goes to does not answer. --yes
# answers the first-publish warning, --url names a port nothing listens on.
HOME="$work/home" row "publish <tape> --url <dead> --yes -o json" publish "$tape" --url "$dead" --yes -o json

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
printf '%-62s %5d %-13s %s\n' "stdout+stderr reader closes mid-run" "${pipe_rc:--1}" "n/a" "(closed; ${pipe_tape:-?})"

cat <<'EOF'

Reading it
  exit 0 ok · 1 usage · 2 unreachable · 3 streams · 4 unavailable
       · 5 publish · 6 interrupted
  A non-zero row whose json-code is "-" asked for JSON and got none: that is
  the TTP-71 bug. A row whose json-code is "not-json" is worse.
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
