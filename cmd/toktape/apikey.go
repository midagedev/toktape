package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/midagedev/toktape/internal/server"
)

// A server that wants a key (llama-server --api-key, vLLM --api-key, a gateway).
// eval, agent and check take it with --api-key-env, by the name of the
// environment variable that holds it: a key on the command line stays in the
// shell's history and is in the process list for every user of the machine.
//
// The key lives in the HTTP client alone (server.WithAPIKey), so no run option,
// tape or message has a field that could carry it.

// declareAPIKeyEnv registers --api-key-env.
func declareAPIKeyEnv(fs *flag.FlagSet) *string {
	return fs.String("api-key-env", "", "environment variable holding the key of the --url server")
}

// keyedClient is hc with the key --api-key-env names, sent to url's origin
// alone; without the flag it is hc. No refusal repeats what was given: a caller
// who passed the key itself would read it back.
func keyedClient(fs *flag.FlagSet, verb, url, name string, hc *http.Client) (*http.Client, *failure) {
	if !flagSet(fs, "api-key-env") {
		return hc, nil
	}
	if url == "" {
		return nil, &failure{code: exitUsage, msg: "toktape " + verb + ": --api-key-env needs --url",
			hint: "the key goes to the one server you name, never to one found by looking at ports"}
	}
	key := strings.TrimSpace(os.Getenv(name))
	if key == "" {
		return nil, &failure{code: exitUsage, msg: "toktape " + verb + ": the environment variable --api-key-env names is not set, or is empty",
			hint: "--api-key-env takes the name of a variable, not the key: export SERVER_KEY=..., then --api-key-env SERVER_KEY"}
	}
	// Out of the environment, so no child process (a container tool that passes
	// its environment on, nvidia-smi) has it.
	os.Unsetenv(name)
	keyed, err := server.WithAPIKey(hc, url, key)
	if err != nil {
		return nil, &failure{code: exitUsage, msg: fmt.Sprintf("toktape %s: --api-key-env: %v", verb, err)}
	}
	return keyed, nil
}

// keyHint is what to do about a 401 or a 403 in a command that takes
// --api-key-env, or fallback for any other failure. keyed says the run sent a
// key.
func keyHint(err error, keyed bool, fallback string) string {
	text := err.Error()
	if !errors.Is(err, server.ErrUnauthorized) && !strings.Contains(text, "HTTP 401") && !strings.Contains(text, "HTTP 403") {
		return fallback
	}
	if keyed {
		return "the server did not accept the key: check the variable --api-key-env names, and that --url is the server's own address (a redirect to another origin is not sent the key)"
	}
	return "the server wants a key: put it in an environment variable and name that with --url URL --api-key-env NAME"
}
