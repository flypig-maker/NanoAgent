package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"nanoagent/internal/llm"
	"nanoagent/internal/memory"
)

func newTestEngine(t *testing.T) *Engine {
	t.Helper()
	e := New(Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		Model:     "test-model",
		MaxSteps:  20,
		SoftLimit: DefaultSoftLimit,
		HardLimit: DefaultHardLimit,
		Log:       func(string) {},
	})
	t.Cleanup(e.Close)
	return e
}

func testToolCall(id, name string, args map[string]any) llm.ToolCall {
	b, _ := json.Marshal(args)
	return llm.ToolCall{
		ID:       id,
		Type:     "function",
		Function: llm.FunctionCall{Name: name, Arguments: string(b)},
	}
}

type fakeStep struct {
	text      string
	toolCalls []llm.ToolCall
	err       error
}

type fakeClient struct {
	mu           sync.Mutex
	script       []fakeStep
	seen         [][]llm.Message
	promptTokens int
}

func newFakeClient(steps ...fakeStep) *fakeClient {
	return &fakeClient{
		script:       append([]fakeStep(nil), steps...),
		promptTokens: 100,
	}
}

func textStep(s string) fakeStep           { return fakeStep{text: s} }
func callStep(calls ...llm.ToolCall) fakeStep { return fakeStep{toolCalls: calls} }

func (f *fakeClient) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, memory.CloneMessages(req.Messages))
	if len(f.script) == 0 {
		return llm.ChatResponse{}, fmt.Errorf("fakeClient script exhausted")
	}
	step := f.script[0]
	f.script = f.script[1:]
	if step.err != nil {
		return llm.ChatResponse{}, step.err
	}
	return llm.ChatResponse{
		Message: llm.Message{Role: "assistant", Content: step.text, ToolCalls: step.toolCalls},
		Usage:   llm.Usage{PromptTokens: f.promptTokens},
	}, nil
}
