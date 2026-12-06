// Package check runs `toktape check`: a fixed set of small cases sent to a
// server's chat endpoint, every answer held to rules its case states, and the
// verdicts recorded on a tape (2026-11-24).
//
// It needs nothing from the engine but its OpenAI-compatible API, so it runs
// against llama-server, Ollama, vLLM, LM Studio and bloomery-serve alike, and
// two tapes of the same case set are a comparison of the same items.
//
// The set is pairs (cases.go): the same task asked plainly, through one user
// turn, and through one template feature. The plain case proves the model can
// give the answer. So a pair whose plain case passes and whose templated case
// fails points at the chat template or at the server's parser, and that pair
// is a template suspect on the tape.
//
// Three rules shape a run:
//
//  1. Nothing here is a token stream. The tape carries one record per case
//     (tape.CheckRecord: the request as sent, the response as received, the
//     answer as a client reads it, every rule's verdict) and Requests stays
//     empty.
//  2. A case the server errors on is an error, never a failure. It is counted
//     on its own, it is in no figure, and it makes its pair no suspect: a
//     server that refused the request said nothing about the template.
//  3. Unknown is "" and prints as "?". The run reads no host figures, so a
//     check tape's host line is empty and its card says so.
package check

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/placement"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// The two ways a run fails. Everything else — a case that fails its rules,
// a case the server errors on — is on the tape and the run succeeds.
var (
	// ErrUnreachable: no server answered, or the one named did not.
	ErrUnreachable = errors.New("check: cannot attach")
	// ErrNoAnswer: the server was reachable and answered no case.
	ErrNoAnswer = errors.New("check: no case was answered")
)

// ChatPath is the route every case is sent to.
const ChatPath = "/v1/chat/completions"

// DefaultTimeout bounds one case's request, send to the last byte.
const DefaultTimeout = 5 * time.Minute

// Options configures one check run.
type Options struct {
	// BaseURL is the server. Empty means discover it, the way record does.
	BaseURL string
	// Candidates are the base URLs discovery probes; nil is
	// server.DefaultCandidates.
	Candidates []string
	// Model is the "model" every request names (`--model`). Empty means the
	// server's own default: nothing on a server that answers /props, the
	// first id /v1/models lists on any other.
	Model string

	Tag, Note string
	// Version is written into tape.RunSummary.ToktapeVersion.
	Version string
	// HTTP sends the requests; nil is a client with DefaultTimeout.
	HTTP *http.Client
	// Progress receives each case's record as it finishes, in send order.
	// Calls are serialised; it must not block.
	Progress func(tape.CheckRecord)
}

// Run performs one check run end to end and returns its tape. Only a server
// that cannot be reached (ErrUnreachable) and a run in which no case was
// answered (ErrNoAnswer) fail it; a case that fails its rules or that the
// server errors on is a record, and the run goes on. A run cancelled part
// way returns what it had.
func Run(ctx context.Context, opts Options) (*tape.Tape, error) {
	set, err := Default()
	if err != nil {
		return nil, err
	}
	hc := opts.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: DefaultTimeout}
	}
	client := server.New(opts.BaseURL, server.WithHTTPClient(hc))
	base := client.BaseURL()
	if base == "" {
		if base, err = client.Discover(ctx, opts.Candidates); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnreachable, err)
		}
	}
	client = client.WithBaseURL(base)
	id, err := client.ProbeEngine(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnreachable, err)
	}

	// /props answered: a server of the llama.cpp protocol, or an engine that
	// declared itself. /props is 404 or 405: the generic OpenAI protocol,
	// which names its models only through /v1/models (TTP-99).
	props, propsErr := client.Props(ctx)
	llamaProtocol := propsErr == nil
	openAIProtocol := errors.Is(propsErr, server.ErrNoProps)
	kind := id.Kind
	switch {
	case llamaProtocol && kind == "":
		// /props without an engine name: the markers name ik_llama.cpp, and
		// a build_info names mainline (server.DetectKind).
		kind = server.DetectKind(props)
	case openAIProtocol:
		kind = tape.ServerOpenAI
	}

	var warnings []string
	model, err := chooseModel(ctx, client, opts.Model, openAIProtocol, &warnings)
	if err != nil {
		return nil, err
	}
	if id == (server.EngineIdentity{}) {
		warnings = append(warnings, "the server answered neither /props nor /v1/models, so its engine and model file are unknown")
	}

	startedAt := time.Now()
	var recs []tape.CheckRecord
	for i := range set.Cases {
		if ctx.Err() != nil {
			break
		}
		rec := send(ctx, hc, base+ChatPath, startedAt, set.Cases[i], model)
		// Cut by the user is the cancel's own spelling, not the stop alone
		// (recgap4, 2026-12-06): a case that failed by itself a moment before
		// the signal is a failure, kept, and the run is judged on it.
		if ctx.Err() != nil && server.IsCancelled(rec.Error) {
			break // not answered, and not failed
		}
		rec.Index = i
		recs = append(recs, rec)
		if opts.Progress != nil {
			opts.Progress(rec)
		}
	}
	finishedAt := time.Now()
	if len(recs) < len(set.Cases) {
		warnings = append(warnings, fmt.Sprintf("the run was cut after %d of %d cases; the tape holds only those", len(recs), len(set.Cases)))
	}

	answered, firstErr := 0, ""
	for _, r := range recs {
		if r.Error == "" {
			answered++
		} else if firstErr == "" {
			firstErr = r.Error
		}
	}
	if answered == 0 {
		if firstErr == "" {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %s", ErrNoAnswer, firstErr)
	}
	if n := len(recs) - answered; n > 0 {
		warnings = append(warnings, fmt.Sprintf("%d of %d cases got no answer and are in no figure; first: %s", n, len(recs), firstErr))
	}

	modelFile, quant := id.ModelFile, id.Quant
	if quant == "" {
		quant = placement.QuantFromFileName(id.ModelPath)
	}
	if opts.Model != "" {
		// The stamp is the model the requests named, whichever way it was
		// chosen (TTP-157).
		modelFile = filepath.Base(opts.Model)
		if q := placement.QuantFromFileName(opts.Model); q != "" {
			quant = q
		}
	}
	slug := modelFile
	if slug == "" {
		slug = "check"
	}
	summary := tape.RunSummary{
		ID:             runID(startedAt, slug),
		ToktapeVersion: opts.Version,
		StartedAt:      startedAt,
		FinishedAt:     finishedAt,
		Server:         tape.ServerInfo{Kind: kind, URL: base, Build: id.Build, Commit: id.Commit},
		Model:          tape.ModelInfo{Path: id.ModelPath, FileName: modelFile, Quant: quant},
		Concurrency:    1,
		Warnings:       warnings,
		Mode:           tape.ModeCheck,
		Check:          summarize(set, recs),
		Tag:            opts.Tag,
		Note:           opts.Note,
	}
	return &tape.Tape{Schema: tape.SchemaVersion, Summary: summary, Checks: recs}, nil
}

// chooseModel settles the "model" every request names, the way record does
// (TTP-157): a server that hosts several has to be told which one, and a
// server that hosts one is left to its own default.
//
//   - model is named: it is sent. On a server that speaks only the OpenAI
//     protocol and lists its models, a name that is not in the listing is
//     refused with the listing, before a request goes out.
//   - nothing is named on a server that answers /props: nothing is sent. Such
//     a server hosts what it loaded, and its listing id can be a local path,
//     which has no business in a tape's requests.
//   - nothing is named, and the server speaks only /v1/models: the first id
//     of the listing is sent (Ollama answers 400 to a request with no
//     model), and a listing of several adds a warning naming the one taken.
//
// openAIProtocol is whether /props answered 404 or 405 (server.ErrNoProps):
// the one case where the listing is all a server says about its models.
func chooseModel(ctx context.Context, client *server.Client, model string, openAIProtocol bool, warnings *[]string) (string, error) {
	var listing []string
	if listed, err := client.Models(ctx); err == nil {
		for _, m := range listed.Data {
			listing = append(listing, m.ID)
		}
	}
	switch {
	case model != "":
		if openAIProtocol && len(listing) > 0 && !slices.Contains(listing, model) {
			return "", fmt.Errorf("--model %q is not one of the %d models the server lists (%s)", model, len(listing), strings.Join(listing, ", "))
		}
		return model, nil
	case !openAIProtocol || len(listing) == 0:
		return "", nil
	}
	if len(listing) > 1 {
		ids := slices.Clone(listing)
		if len(ids) > 5 {
			ids = ids[:5]
		}
		*warnings = append(*warnings, fmt.Sprintf("the server lists %d models; the run requested %s, the first one. Name one with --model (%s)",
			len(listing), listing[0], strings.Join(ids, ", ")))
	}
	return listing[0], nil
}

// send sends one case and returns its record. A request that was not
// answered — a transport failure, a status outside 2xx, a body that is not a
// chat completion — is a record with Error and no verdicts.
func send(ctx context.Context, hc *http.Client, url string, t0 time.Time, c *Case, model string) tape.CheckRecord {
	rec := tape.CheckRecord{
		CaseID: c.ID, Pair: c.Pair, Variant: c.Variant, Feature: c.Feature,
		Request: c.body(model),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rec.Request))
	if err != nil {
		rec.Error = err.Error()
		return rec
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "toktape")
	sent := time.Now()
	rec.SentAt = sent.Sub(t0)
	resp, err := hc.Do(req)
	if err != nil {
		rec.Error = failure(ctx, err)
		return rec
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	resp.Body.Close()
	rec.Elapsed = time.Since(sent)
	if rerr != nil {
		rec.Error = failure(ctx, rerr)
		return rec
	}
	// The body received rides on the record whatever the status said. One
	// that is not JSON cannot ride in a RawMessage; the error text carries
	// its start instead.
	if json.Valid(raw) {
		rec.Response = raw
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rec.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, clip(string(raw), 200))
		return rec
	}
	r, perr := readReply(raw)
	if perr != nil {
		rec.Error = perr.Error()
		return rec
	}
	rec.Content, rec.Reasoning, rec.ToolCalls = r.Content, r.Reasoning, r.ToolCalls
	rec.Assertions = judge(c, r)
	rec.Pass = true
	for _, a := range rec.Assertions {
		rec.Pass = rec.Pass && a.Pass
	}
	return rec
}

// failure is the text a request's transport failure leaves in a record: the
// one spelling of a cancel (server.CancelledStream) when ctx ended the request,
// and the error's own words when it failed on its own. Run reads the spelling
// to tell a case the stop cut from one that failed.
func failure(ctx context.Context, err error) string {
	if server.ClientCancelled(ctx, err) {
		return server.CancelledStream(ctx, 0, err).Error()
	}
	return err.Error()
}

// runID is <yyyymmdd>-<hhmmss>-<model slug>, the recorder's run id.
func runID(t time.Time, slug string) string {
	return t.Format("20060102-150405") + "-" + tape.SlugFromModel(slug)
}
