package eval

import (
	"testing"

	"github.com/midagedev/toktape/internal/server"
)

// A server that reports its model path but no quant (bloomery-serve's /props)
// still gets a quant on the card, read from the file name.
func TestModelInfoReadsTheQuantFromTheFileName(t *testing.T) {
	got := modelInfo(server.EngineIdentity{ModelPath: "/models/Qwen3.8-27B/Qwen3.8-27B-Q4_K_M.gguf", ModelFile: "Qwen3.8-27B-Q4_K_M.gguf"})
	if got.Quant != "Q4_K_M" {
		t.Errorf("quant %q, want Q4_K_M", got.Quant)
	}
	if got := modelInfo(server.EngineIdentity{ModelPath: "/m/x-Q4_K_M.gguf", Quant: "IQ2_XXS"}); got.Quant != "IQ2_XXS" {
		t.Errorf("a reported quant was replaced: %q", got.Quant)
	}
}
