# Engines

toktape talks to a server over HTTP. It does not care which binary is behind
the port, but what the server answers decides what the card can say. There
are three ways a server is read.

| Mode | The server answers | Rates on the card | ENGINE row |
| --- | --- | --- | --- |
| llama | `/props` and llama.cpp `timings` | server-timed | `llama-server` or `ik_llama.cpp`, build and commit |
| self-declared | `/props` with an `engine` object | server-timed | the name and version the engine gave |
| OpenAI | `/v1/models` and chat completions only | `client-timed` | `openai`, plus your `--engine` text as a claim |

In llama mode the flags come from the server's argv and the model shape from
the GGUF header. In self-declared mode both come from the `engine` object.
In OpenAI mode neither exists: the card names the model id and nothing else
about it, and you compare a client-timed run only with other client-timed
runs. `--engine-kind openai` forces this mode; it is picked by itself when a
server answers `/v1/models` but not `/props`.

## The list

"Measured" means a real run was recorded against that engine and the card
was checked. "Compatible" means it speaks a protocol above but nobody has
recorded it yet; it should work, and an issue is welcome when it does not.

| Engine | Mode | Measured | Notes |
| --- | --- | --- | --- |
| llama-server (llama.cpp) | llama | yes | the engine toktape is built against |
| ik_llama.cpp | llama | 7b79b229, 2026-09-13 | its `/props` names no engine; on the same machine toktape reads the binary's path and checkout for the kind and the commit, and with `--url` from elsewhere the row says `?` |
| ExLlamaV3 | self-declared | 2026-09-15 | exllamav3 has no HTTP server of its own; it is measured behind a front that answers `/props` with an `engine` object |
| Strata | llama | 2026-10-06 | sends llama.cpp `timings`, so rates are server-timed; memory and GPU are counted over its process tree. Known gap: the ENGINE row says `llama-server Strata <version>`. Listens on 8095, so pass `--url` |
| Ollama | OpenAI | 0.34.2, 2026-09-21 | found on 11434 without `--url`; thinking tokens are counted |
| vLLM | OpenAI | 0.29.0 (CPU build), 2026-09-21 | `max_model_len` is read as the context; the token count is asked on every chunk |
| LM Studio | OpenAI | compatible | found on 1234 without `--url` |
| SGLang | OpenAI | compatible | |
| TabbyAPI | OpenAI | compatible | |
| mlx-lm | OpenAI | compatible | |
| mistral.rs | OpenAI | compatible | it has no `/props`; the runs measured so far went through a private front that adds one |

Any other server that answers `/props` with an `engine` object is read the
self-declared way; the fields are in `internal/server/client.go`
(`EngineProps`). A front that sits over another process can name that process
in `engine.server_pid`, and memory, faults and GPU are then counted for it
and not for the front.

## Finding the server

With no `--url`, toktape tries these ports in order and takes the first that
answers `/props`, then the first that answers `/v1/models`:
8080, 8081, 8001, 8000, 5000, 11434 (Ollama), 1234 (LM Studio). For anything
else, pass `--url`.

## Decision runs

`toktape decide` posts to `/v1/systemone`, which is not an OpenAI route.
bloomery is the one engine that serves it today.
