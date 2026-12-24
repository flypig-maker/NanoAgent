package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nanoagent/internal/fsutil"
	"nanoagent/internal/llm"
	"nanoagent/internal/policy"
)

func TestRunLoopPairsToolMessages(t *testing.T) {
	e := newTestEngine(t)
	if err := os.WriteFile(filepath.Join(e.Config.Workspace, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	c := newFakeClient(
		callStep(testToolCall("c1", "read_file", map[string]any{"path": "a.txt"})),
		textStep("内容是 hello"),
	)
	s := e.NewSession("t1", SessionOptions{
		Ask:     func(string, map[string]any) (string, string) { return "n", "" },
		Persist: false,
	})
	out, err := e.Run(context.Background(), s, "读 a.txt", c)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if out != "内容是 hello" {
		t.Fatalf("unexpected reply: %q", out)
	}
	wantRoles := []string{"system", "user", "assistant", "tool", "assistant"}
	if len(s.Messages) != len(wantRoles) {
		t.Fatalf("expected %d messages, got %d", len(wantRoles), len(s.Messages))
	}
	for i, r := range wantRoles {
		if s.Messages[i].Role != r {
			t.Fatalf("messages[%d].Role = %q, want %q", i, s.Messages[i].Role, r)
		}
	}
	if s.Messages[3].ToolCallID != "c1" || s.Messages[3].Content != "hello" {
		t.Fatalf("unexpected tool message: %+v", s.Messages[3])
	}
	if _, err := json.Marshal(s.Messages); err != nil {
		t.Fatalf("messages must be JSON serializable: %v", err)
	}
}

func TestMemorySnapshotAndPermissions(t *testing.T) {
	e := newTestEngine(t)
	if fsutil.IsRelativeTo(e.Memory.File(), e.Config.Workspace) {
		t.Fatalf("MEMORY.md must reside outside workspace")
	}
	e.Memory.Remember("add", "回答用中文", "")
	s1 := e.NewSession("m1", SessionOptions{Persist: false})
	if !strings.Contains(s1.Messages[0].Content, "回答用中文") {
		t.Fatalf("expected memory snapshot in session 1 system prompt")
	}
	e.Memory.Remember("add", "新记的一条", "")
	if strings.Contains(s1.Messages[0].Content, "新记的一条") {
		t.Fatalf("existing session snapshot must stay frozen")
	}
	s2 := e.NewSession("m2", SessionOptions{Persist: false})
	if !strings.Contains(s2.Messages[0].Content, "新记的一条") {
		t.Fatalf("new session should include updated memory")
	}
	if e.SubagentToolset("worker")["remember"] {
		t.Fatalf("worker subagent must not have remember")
	}
	var seen []string
	pm := policy.NewManager(e.Config.Workspace, e.ToolRisk, func(name string, args map[string]any) (string, string) {
		seen = append(seen, name)
		return "n", "不用记"
	})
	d := pm.Check("remember", map[string]any{"action": "add", "text": "用户住在上海"})
	if d.Allowed || len(seen) != 1 || seen[0] != "remember" {
		t.Fatalf("expected remember to require confirmation, got decision=%+v seen=%v", d, seen)
	}
}

func TestScheduleToolNeedsChat(t *testing.T) {
	e := newTestEngine(t)
	out := e.Registry.Execute(context.Background(), "schedule_task", map[string]any{
		"spec":   "every 1h",
		"prompt": "x",
	})
	if !strings.HasPrefix(out, "Error") {
		t.Fatalf("expected error without chat_id, got %q", out)
	}

	ctx := withRunContext(context.Background(), &runContext{ChatID: "oc_5"})
	out = e.Registry.Execute(ctx, "schedule_task", map[string]any{
		"spec":   "daily 09:00",
		"prompt": "早报",
		"allow":  "fetch_url",
	})
	if !strings.Contains(out, "已创建任务") {
		t.Fatalf("expected created message, got %q", out)
	}
	listed := e.Registry.Execute(ctx, "list_tasks", map[string]any{})
	if !strings.Contains(listed, "早报") {
		t.Fatalf("expected task in list_tasks, got %q", listed)
	}
	bad := e.Registry.Execute(ctx, "schedule_task", map[string]any{
		"spec":   "every 1h",
		"prompt": "x",
		"allow":  "run_shell",
	})
	if !strings.HasPrefix(bad, "Error") {
		t.Fatalf("expected error for run_shell preauth, got %q", bad)
	}
}

type streamingFakeClient struct {
	chunks []llm.StreamDelta
}

func (s *streamingFakeClient) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: llm.AssistantMessage("non-stream")}, nil
}

func (s *streamingFakeClient) ChatStream(ctx context.Context, req llm.ChatRequest, onDelta func(llm.StreamDelta)) (llm.ChatResponse, error) {
	var rBuf, cBuf strings.Builder
	for _, ch := range s.chunks {
		rBuf.WriteString(ch.ReasoningContent)
		cBuf.WriteString(ch.Content)
		if onDelta != nil {
			onDelta(ch)
		}
	}
	return llm.ChatResponse{
		Message: llm.Message{Role: "assistant", Content: cBuf.String(), ReasoningContent: rBuf.String()},
		Usage:   llm.Usage{PromptTokens: 42, CompletionTokens: 8, TotalTokens: 50},
	}, nil
}

func TestRunStreamsDeltas(t *testing.T) {
	e := newTestEngine(t)
	c := &streamingFakeClient{chunks: []llm.StreamDelta{
		{ReasoningContent: "想"},
		{ReasoningContent: "想"},
		{Content: "你好"},
		{Content: "，Go"},
	}}
	s := e.NewSession("stream-1", SessionOptions{Persist: false})
	var gotR, gotC strings.Builder
	reply, err := e.Run(context.Background(), s, "hi", c, WithDelta(func(d llm.StreamDelta) {
		gotR.WriteString(d.ReasoningContent)
		gotC.WriteString(d.Content)
	}))
	if err != nil {
		t.Fatalf("run stream: %v", err)
	}
	if reply != "你好，Go" || gotC.String() != "你好，Go" || gotR.String() != "想想" {
		t.Fatalf("unexpected stream output: reply=%q content=%q reasoning=%q", reply, gotC.String(), gotR.String())
	}
	if s.PromptTokens != 42 {
		t.Fatalf("expected PromptTokens=42, got %d", s.PromptTokens)
	}
}

func TestLoopCancelPreservesToolCallPairing(t *testing.T) {
	e := newTestEngine(t)
	ctx, cancel := context.WithCancel(context.Background())

	e.Registry.Register("cancel_now", "cancels ctx", nil, func(context.Context, map[string]any) (string, error) {
		cancel()
		return "done", nil
	})
	e.SetToolRisk("cancel_now", policy.RiskSafe)

	c := newFakeClient(
		callStep(
			testToolCall("c1", "cancel_now", map[string]any{}),
			testToolCall("c2", "list_dir", map[string]any{"path": "."}),
		),
		textStep("should not reach"),
	)
	s := e.NewSession("cancel-1", SessionOptions{Persist: false})
	_, err := e.Run(ctx, s, "测试取消配对", c)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	// system, user, assistant(c1,c2), tool(c1), tool(c2)
	if len(s.Messages) != 5 {
		t.Fatalf("expected 5 messages with paired tool results, got %d: %+v", len(s.Messages), s.Messages)
	}
	if s.Messages[3].Role != "tool" || s.Messages[3].ToolCallID != "c1" || !strings.Contains(s.Messages[3].Content, "[已取消]") {
		t.Fatalf("unexpected tool message for c1: %+v", s.Messages[3])
	}
	if s.Messages[4].Role != "tool" || s.Messages[4].ToolCallID != "c2" || !strings.Contains(s.Messages[4].Content, "[已取消]") {
		t.Fatalf("unexpected tool message for c2: %+v", s.Messages[4])
	}
}

func TestLoopDetectionWarnsAndBreaks(t *testing.T) {
	e := newTestEngine(t)
	e.Registry.Register("noop", "does nothing", nil, func(context.Context, map[string]any) (string, error) {
		return "same", nil
	})
	e.SetToolRisk("noop", policy.RiskSafe)

	steps := make([]fakeStep, 0, LoopBreakThreshold+2)
	for i := 0; i < LoopBreakThreshold+1; i++ {
		steps = append(steps, callStep(testToolCall("r"+string(rune('1'+i)), "noop", map[string]any{"k": "v"})))
	}
	steps = append(steps, textStep("unreachable"))

	c := newFakeClient(steps...)
	s := e.NewSession("loop-1", SessionOptions{Persist: false})
	out, err := e.Run(context.Background(), s, "死循环测试", c, WithMaxSteps(15))
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if !strings.Contains(out, "死循环保护") {
		t.Fatalf("expected loop break message, got %q", out)
	}
	sawWarn := false
	for _, m := range s.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "[系统提示]") {
			sawWarn = true
			break
		}
	}
	if !sawWarn {
		t.Fatalf("expected loop warning injected into tool message")
	}
}

func TestConsecutiveErrorBreak(t *testing.T) {
	e := newTestEngine(t)
	steps := make([]fakeStep, 0, ErrorBreakThreshold+2)
	for i := 0; i < ErrorBreakThreshold+1; i++ {
		steps = append(steps, callStep(testToolCall("e"+string(rune('1'+i)), "missing_tool", map[string]any{"i": i})))
	}
	c := newFakeClient(steps...)
	s := e.NewSession("err-loop-1", SessionOptions{
		Persist: false,
		Ask:     func(string, map[string]any) (string, string) { return "y", "" },
	})
	out, err := e.Run(context.Background(), s, "连续报错测试", c, WithMaxSteps(15))
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if !strings.Contains(out, "死循环保护") {
		t.Fatalf("expected error break message, got %q", out)
	}
}
