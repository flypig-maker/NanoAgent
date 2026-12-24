package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nanoagent/internal/llm"
)

func TestExploreToolsetIsReadOnly(t *testing.T) {
	e := newTestEngine(t)
	explore := e.SubagentToolset("explore")
	for _, must := range []string{"read_file", "list_dir", "load_skill"} {
		if !explore[must] {
			t.Fatalf("explore toolset missing %s", must)
		}
	}
	for _, forbid := range []string{"write_file", "run_shell", "delegate", "delegate_parallel", "schedule_task", "submit_plan", "remember"} {
		if explore[forbid] {
			t.Fatalf("explore toolset must not contain %s", forbid)
		}
	}
	worker := e.SubagentToolset("worker")
	if !worker["write_file"] || !worker["run_shell"] || worker["delegate"] || worker["remember"] {
		t.Fatalf("unexpected worker toolset: %v", worker)
	}
}

func TestDelegateReturnsOnlyConclusion(t *testing.T) {
	e := newTestEngine(t)
	if err := os.WriteFile(filepath.Join(e.Config.Workspace, "big.txt"), []byte(strings.Repeat("x", 5000)), 0o644); err != nil {
		t.Fatalf("write big.txt: %v", err)
	}
	c := newFakeClient(
		callStep(testToolCall("p1", "delegate", map[string]any{"task": "读 big.txt，告诉我它有多长", "kind": "explore"})),
		callStep(testToolCall("s1", "read_file", map[string]any{"path": "big.txt"})),
		textStep("big.txt 有 5000 个字符"),
		textStep("子 Agent 说文件有 5000 个字符"),
	)
	s := e.NewSession("main", SessionOptions{
		Ask:     func(string, map[string]any) (string, string) { return "n", "" },
		Persist: false,
	})
	out, err := e.Run(context.Background(), s, "big.txt 多长？", c)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "子 Agent 说文件有 5000 个字符" {
		t.Fatalf("unexpected output: %q", out)
	}
	var toolMsgs []string
	for _, m := range s.Messages {
		if m.Role == "tool" {
			toolMsgs = append(toolMsgs, m.Content)
		}
	}
	if len(toolMsgs) != 1 || !strings.Contains(toolMsgs[0], "5000 个字符") || strings.Contains(toolMsgs[0], "xxxx") {
		t.Fatalf("expected only conclusion in parent context, got %v", toolMsgs)
	}
	subReq := c.seen[1]
	if subReq[0].Content != SubSystem || len(subReq) != 2 {
		t.Fatalf("expected isolated subagent prompt with 2 messages, got %+v", subReq)
	}
}

func TestSubCannotUseToolsNotGiven(t *testing.T) {
	e := newTestEngine(t)
	c := newFakeClient(
		callStep(testToolCall("s1", "write_file", map[string]any{"path": "sub-should-not-write.txt", "content": "x"})),
		textStep("写不了"),
	)
	sub := e.NewSession("sub", SessionOptions{
		Ask:     func(string, map[string]any) (string, string) { return "y", "" },
		Persist: false,
		Tools:   e.SubagentToolset("explore"),
		System:  "sub",
		Depth:   1,
	})
	if _, err := e.Run(context.Background(), sub, "写个文件", c); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(sub.Messages[3].Content, "未授权工具 write_file") {
		t.Fatalf("expected tool whitelist block, got %q", sub.Messages[3].Content)
	}
	if _, err := os.Stat(filepath.Join(e.Config.Workspace, "sub-should-not-write.txt")); !os.IsNotExist(err) {
		t.Fatalf("file must not be created")
	}
}

func TestNoNestedDelegation(t *testing.T) {
	e := newTestEngine(t)
	sub := e.NewSession("sub", SessionOptions{Persist: false, System: "sub", Depth: 1})
	ctx := withRunContext(context.Background(), &runContext{Session: sub, Client: newFakeClient(), Model: "m"})
	out := e.Registry.Execute(ctx, "delegate", map[string]any{"task": "再派一个"})
	if !strings.Contains(out, "不可继续派生") {
		t.Fatalf("expected nested delegation error, got %q", out)
	}
}

type parallelFakeClient struct {
	mainCalls int32
	inFlight  int32
	maxFlight int32
	mu        sync.Mutex
}

func (p *parallelFakeClient) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	if req.Messages[0].Content == SubSystem {
		cur := atomic.AddInt32(&p.inFlight, 1)
		p.mu.Lock()
		if cur > p.maxFlight {
			p.maxFlight = cur
		}
		p.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		atomic.AddInt32(&p.inFlight, -1)
		return llm.ChatResponse{Message: llm.AssistantMessage("完成：" + req.Messages[1].Content)}, nil
	}
	n := atomic.AddInt32(&p.mainCalls, 1)
	if n == 1 {
		return llm.ChatResponse{Message: llm.AssistantMessage("", testToolCall("dp1", "delegate_parallel", map[string]any{
			"tasks": []string{"A", "B", "C"},
		}))}, nil
	}
	return llm.ChatResponse{Message: llm.AssistantMessage("汇总：" + req.Messages[len(req.Messages)-1].Content)}, nil
}

func TestDelegateParallelRunsConcurrently(t *testing.T) {
	e := newTestEngine(t)
	client := &parallelFakeClient{}
	s := e.NewSession("main", SessionOptions{Persist: false})
	out, err := e.Run(context.Background(), s, "并行调查", client)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "完成：A") || !strings.Contains(out, "完成：B") || !strings.Contains(out, "完成：C") {
		t.Fatalf("expected all 3 conclusions, got %q", out)
	}
	client.mu.Lock()
	maxF := client.maxFlight
	client.mu.Unlock()
	if maxF < 2 {
		t.Fatalf("expected concurrent execution (maxFlight >= 2), got %d", maxF)
	}
}
