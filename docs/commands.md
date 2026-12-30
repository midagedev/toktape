# Commands

[← README](../README.md)

| verb | what it does | example |
| --- | --- | --- |
| `record` | attach and record a run; the default verb | `toktape --sessions 4 --for 30s` |
| `chat` | talk to the server; every answer timed, `/exit` saves the tape and prints the card | `toktape chat` |
| `agent` | give the model coding tasks and tools, score the files it leaves; `--table` compares such runs | `toktape agent --tasks fix,spec` |
| `card` | re-render a card from a tape | `toktape card <tape> -o png` |
| `play` | replay a run on the live screen | `toktape play <tape> --speed 4` |
| `render` | render a run as GIF, mp4, asciicast or PNG frames | `toktape render <tape> --mp4 clip.mp4` |
| `ls` | list recorded runs | `toktape ls` |
| `log` | the experiment ledger of every run | `toktape log --sort decode` |
| `compare` | diff two runs, metrics and flags | `toktape compare a.toktape b.toktape` |
| `eval` | ask a model fixed task suites and score the answers; compare the tapes | `toktape eval --suites kmmlu,tools --parallel 4` |
| `publish` | upload a run and print its link | `toktape publish <tape>` |
| `profile` | name the author every publish carries | `toktape profile --name NAME --link URL --avatar FILE --bio TEXT` |
| `runs` | list what is published, filtered and ordered like the site | `toktape runs --gpu rtx-3090 --sort decode` |
| `show` | read one published run; `--save` fetches its record | `toktape show <id> --save run.toktape` |
| `reindex` | recompute a published run's search row from its record — the figures a newer toktape indexes | `toktape reindex <id>` |
| `version` | print the version | `toktape version` |

A recording ends on the clock — twenty seconds by default, `--for 30s` to aim
it — because the same 256 tokens is two seconds on one machine and two
minutes on another; nothing is cut under 64 tokens, and `--n-predict` is the
cap that also applies (naming it turns the clock off). `--sessions` past
eight needs `--max-sessions` naming the same number; `--prompt` (repeatable)
or `--prompts` (a JSONL file, one round per line) replace the built-in set;
`--spec-n-max 3,5` runs the set once per speculative `n_max` into one tape.

`toktape chat` is the same attach with a conversation instead of the built-in
set: one stream, the history sent whole every turn, no clock, and an answer
capped only by `--n-predict` or by the room left in the slot. Enter sends,
alt+enter is a new line, ctrl+c stops the answer in flight and keeps the
session, and `/exit` (or ctrl+d on an empty line) saves. The time spent typing
between turns enters no rate. A chat tape holds the conversation's text: it
stays out of `log`, `compare` will not set it against a benchmark, and
`publish` refuses it unless `--include-conversation` is given.

How the request is shaped moves the number as much as the server's flags:
greedy against the server's default sampling against thinking left on is an
eleven per cent spread on one engine, so `record` names all three — `--temp`,
`--no-think`, `--endpoint chat|completion`, and `--param key=value` for
anything else the build honours. Whatever is sent is recorded and named on
the card.

`-o FORMAT` is llama-bench's `-o` with llama-bench's words: `json`, `jsonl`,
`md` (the card in a fence, a llama-bench table, a Reproduce block), `csv`,
`tsv`, `sql`. `toktape log -o sql | sqlite3 runs.db` is a database. Unknown
is `?` on the terminal, empty in exports, `NULL` in sql.

Runs append to `runs.tsv` beside the tapes, so a sweep is one table; label
runs with `--tag` and `--note`, and `log` takes `--sort`, `--model`, `--tag`
and `--limit N` to read it back:

```sh
toktape --tag ngl=40 --note "fa on"     # record, labelled
toktape log --sort decode                # which setting won
toktape log --tag ngl -o md              # paste into an issue
toktape log --rebuild                    # regenerate from the tapes
```

```sh
toktape log -o sql | sqlite3 runs.db
duckdb -c "select tag, decode_tok_s from read_csv('~/.toktape/runs/runs.tsv')"
```

`toktape eval` asks what a model answers, not how fast. It sends the items of
fixed suites to an OpenAI-compatible server at temperature 0, scores each reply
by a rule, and writes an eval tape; `toktape eval --help` has every flag, and
[what an eval score is a score of](measurement.md#what-an-eval-score-is-a-score-of)
says how to read the card. `--parallel N` keeps up to N items in flight. The
tape holds the items in their own order and records N, because a server that
batches streams may answer differently than one stream at a time. To compare
several files of one model, serve them one after another, run each with the
same flags, and put the tapes in one table with the baseline first:

```sh
toktape eval --suites kmmlu,mmlupro,tools --parallel 4 --tag q8 --out q8   # once per file
toktape eval --table q8/*.toktape q4/*.toktape q3/*.toktape                # q8 is the baseline
toktape eval --table q8/*.toktape q4/*.toktape --markdown                  # to paste; -o json for a script
```

A row holds the tape's n, score and Wilson 95 % interval, the difference to the
baseline in points, the items only one of the two got right, McNemar's exact p
over the items both answered, and the median output tokens per item. Tapes of
different items or thinking modes are refused, and so is a cap-bound row unless
`--allow-cap-bound`. `--paired A B` is the same test for two tapes with the full
split.

`-o json` makes any of the three one JSON object on stdout: a run prints what
`toktape card <tape> -o json` prints for its tape (progress and the tape's path
are on stderr), `--paired` and `--table` their rows and notes. `-o md` is the
same for text to paste, and `--markdown` is another name for it.

A server started with a key (`llama-server --api-key`, a gateway) is asked with
`--url URL --api-key-env NAME`, in `eval`, `agent` and `check`. `NAME` is the
environment variable that holds the key; the flag never takes the key itself. The
key is sent to that server's own origin and to no other, a redirect included, and
no tape, card or message holds it. A reply that quotes the key is stored with
`[api key]` in its place.

```sh
export SERVER_KEY=...    # or read it from a file, so it is not in the history
toktape eval --url https://llm.example --api-key-env SERVER_KEY --suites tools
```

The `tools` suite, asked for by name, offers tools and scores the calls: 60
items in six families of ten, a third of them in Korean. No tool runs and no
model judges.

| family | the item | right when |
| --- | --- | --- |
| `args` | one tool, typed arguments (string, integer, number, boolean, enum, array, object) | the one call, every value equal |
| `pick` | several similar tools | the one that fits is called |
| `two` | two independent calls in one turn | both calls, in either order |
| `none` | no tool fits, or the answer is in the prompt | text and no call; the text is not judged |
| `escape` | quotes, newlines, backslashes, paths, code, Korean, closing tags and braces in an argument | the text arrives unchanged |
| `result` | a tool result is in the conversation | the next call uses it |

Numbers are equal by value (5.0 is 5); there is no other tolerance. A wrong item
has one code, in its record (`fail_code`) and counted by family on the card:
`no_call`, `wrong_tool`, `bad_json`, `wrong_args`, `extra_call`,
`called_when_not_needed`, `empty_reply` (`none`: no call and no text) and `cut`
(the token cap or the wall limit ended the reply). The request leaves
`tool_choice` and `parallel_tool_calls` out, so the server's defaults and its
call parser are part of what is measured.

A clip renders from the tape, never a screen recording, and plays at 1:1 —
nothing is compressed unless you ask, because a clip that sped a run up would
be lying about the one number the page is about. `--prefill-lead 3s` opens it
just before the first token. An mp4 carries a soundtrack made from the tape:
ticks you can count on a slow run, a texture on a fast one, a chime at each
stream's first token, and a chord on the card. `--mute` drops it.

```sh
toktape render ~/.toktape/runs/<id>.toktape
toktape render ~/.toktape/runs/<id>.toktape --mp4 clip.mp4 --cast clip.cast
```

## Coding tasks

`toktape agent` measures whether a model finishes small coding tasks, not how
fast it streams. A task is a directory of files and one instruction. The model
works on it with four tools (`write_file`, `read_file`, `shell`, `done`) over
`/v1/chat/completions`, and a checker it never saw then runs on the files it
left. `toktape agent --list` prints the tasks and their caps.

```sh
toktape agent --list
toktape agent --url http://127.0.0.1:8080 --tag q8
toktape agent --url http://127.0.0.1:8080 --tag q4
toktape agent --table q8.toktape q4.toktape
```

**Commands the model writes run only in the sandbox**: a container with no
network (docker or podman, with the image already pulled), or on Linux a network
namespace. macOS needs a container. With neither, the suite is refused with exit
code 4; it never runs bare.

**The score** is the solved episodes over the ones that ran to an end, with the
Wilson 95 % interval. An episode is one attempt at one task. It counts as solved
only when the checker passed and the model called `done`; running into a turn,
wall or token cap, or filling the server's context, counts as not solved. An episode the server or the sandbox
failed is counted apart as `env` and is in no n. With `--trials` above 1 the
interval is over the first trials alone, because the trials of one task are not
independent; requests are at temperature 0, where a server may answer every trial
the same way.

**`--table`** takes the baseline first. It counts a task as solved when the
majority of its trials passed, and prints each tape's share and interval, the
difference, the tasks only one side solved, and McNemar's exact test on those.
Tapes with different tasks, seeds or thinking modes are refused by name; a
different token cap or trial count is a note under the table. A task some tape
has no verdict on is left out of every row and named.

`--budget 2h` starts no episode after two hours and names what it left out. A
signal keeps the finished episodes in a partial tape and exits 6.
`-o json` prints one object: the run summary (what `toktape card <tape> -o json`
prints; the tape's path is on stderr), the list or the table. A server that wants
a key takes `--api-key-env`, as `eval` does.

## Images

`toktape --image FILE` sends a picture with the prompt, so a multimodal
server's prefill can be measured with the picture in it. It is repeatable and
takes png, jpeg or webp up to 20 MB; any other file is refused by name before
the run. `--image builtin` sends a small test image embedded in the binary (a
red circle top left, a green triangle in the centre, a blue square bottom
right, and one line of text), so `toktape --image builtin` is a complete
check with no file and no flag to learn. With no `--prompt` the question is
`Describe this image in detail: every object, its colour and where it is.`,
which has a checkable answer for the built-in image.

```sh
toktape --image builtin
toktape --image cat.jpg --prompt "What breed is it?"
toktape --prompts set.jsonl      # a line may carry "images": ["a.png", "builtin"]
```

The request is the OpenAI chat shape, the text part first and one `image_url`
part with a `data:` URL per picture, which llama-server and bloomery both
take. Before sending, `record` reads `/props`: `modalities.vision: false`
refuses the run with the flag that fixes it (`--mmproj <file>` on
llama-server), and a server that does not say (an older build, another
engine) is sent the image anyway and the tape carries a caveat that vision was
not confirmed. The prefill figures stay the server's own `prompt_n` and
`prompt_ms`, which include the image; no engine reports image tokens or
encode time, so toktape prints neither. The text card gets one line under Prefill, `Image  1 × 640×480 PNG (builtin) · prefill includes it`, and a caveat says the recorded rendered prompt leaves the images out, since `/apply-template` takes text only.

The tape records each image as a reference (name, sha256, size, type,
dimensions) and never its pixels. `publish` keeps the references; with
`--no-text` a file's name becomes `image` (the built-in's name stays), and the
`--dry-run` listing has an `images` line saying what travels.
