package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nanoagent/internal/channel"
	"nanoagent/internal/engine"
	"nanoagent/internal/llm"
	"nanoagent/internal/memory"
	"nanoagent/internal/scheduler"
)

type fakeStep struct {
	text      string
	toolCalls []llm.ToolCall
	err       error
}

type fakeClient struct {
	mu     sync.Mutex
	script []fakeStep
}

func newFakeClient(steps ...fakeStep) *fakeClient {
	return &fakeClient{script: append([]fakeStep(nil), steps...)}
}

func (f *fakeClient) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.script) == 0 {
		return llm.ChatResponse{}, fmt.Errorf("script exhausted")
	}
	step := f.script[0]
	f.script = f.script[1:]
	if step.err != nil {
		return llm.ChatResponse{}, step.err
	}
	return llm.ChatResponse{
		Message: llm.Message{Role: "assistant", Content: step.text, ToolCalls: step.toolCalls},
		Usage:   llm.Usage{PromptTokens: 100},
	}, nil
}

func toolCall(id, name string, args map[string]any) llm.ToolCall {
	b, _ := json.Marshal(args)
	return llm.ToolCall{
		ID:       id,
		Type:     "function",
		Function: llm.FunctionCall{Name: name, Arguments: string(b)},
	}
}

type sentMsg struct {
	chatID string
	text   string
}

type fakeChannel struct {
	mu       sync.Mutex
	incoming []channel.Message
	sent     []sentMsg
	pending  []channel.Message
}

func newFakeChannel(incoming ...channel.Message) *fakeChannel {
	return &fakeChannel{incoming: append([]channel.Message(nil), incoming...)}
}

func (c *fakeChannel) Fetch(ctx context.Context, timeout time.Duration) ([]channel.Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.incoming) == 0 {
		return nil, nil
	}
	msg := c.incoming[0]
	c.incoming = c.incoming[1:]
	return []channel.Message{msg}, nil
}

func (c *fakeChannel) Poll(ctx context.Context, timeout time.Duration) ([]channel.Message, error) {
	c.mu.Lock()
	if len(c.pending) > 0 {
		out := c.pending
		c.pending = nil
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()
	return c.Fetch(ctx, timeout)
}

func (c *fakeChannel) Send(ctx context.Context, chatID, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, sentMsg{chatID: chatID, text: text})
	return nil
}

func (c *fakeChannel) PushPending(msg channel.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = append(c.pending, msg)
}

func newTestEngine(t *testing.T) *engine.Engine {
	t.Helper()
	eng := engine.New(engine.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		Model:     "test-model",
		Log:       func(string) {},
	})
	t.Cleanup(eng.Close)
	return eng
}

func TestChatAskWithReasonAndBuffer(t *testing.T) {
	ch := newFakeChannel(
		channel.Message{ChatID: "oc_1", UserID: "ou_1", Text: "顺便问个问题"},
		channel.Message{ChatID: "oc_2", UserID: "ou_2", Text: "别的人"},
		channel.Message{ChatID: "oc_1", UserID: "ou_1", Text: "n 先列出来"},
	)
	ask := MakeChatAsk(context.Background(), ch, "oc_1", "ou_1", 5*time.Second)
	ans, note := ask("run_shell", map[string]any{"command": "rm a"})
	if ans != "n" || note != "先列出来" {
		t.Fatalf("unexpected answer (%q, %q)", ans, note)
	}
	if len(ch.pending) != 2 {
		t.Fatalf("expected 2 buffered messages, got %v", ch.pending)
	}
	if strings.Contains(ch.sent[0].text, "a 本会话一直允许") {
		t.Fatalf("run_shell prompt must not offer always-allow")
	}
}

func TestChatAskTimeout(t *testing.T) {
	ask := MakeChatAsk(context.Background(), newFakeChannel(), "oc_1", "ou_1", 200*time.Millisecond)
	ans, note := ask("run_shell", map[string]any{"command": "ls"})
	if ans != "n" || note != "确认超时" {
		t.Fatalf("expected timeout denial, got (%q, %q)", ans, note)
	}
}

func TestAllowlistConfirmAndRollback(t *testing.T) {
	eng := newTestEngine(t)
	var logs []string
	eng.Config.Log = func(s string) { logs = append(logs, s) }

	b := New(eng, map[string]bool{"ou_owner": true})
	b.SessionPrefix = "feishu"
	b.ConfirmWait = 2 * time.Second
	ch := newFakeChannel()
	sessions := make(map[string]*engine.Session)
	ctx := context.Background()

	// 非白名单拦截
	b.HandleMessage(ctx, ch, newFakeClient(), sessions, channel.Message{
		ChatID: "oc_stranger", UserID: "ou_other", Text: "hi",
	})
	if len(ch.sent) != 0 || len(sessions) != 0 || len(logs) == 0 || !strings.Contains(logs[0], "ou_other") {
		t.Fatalf("unauthorized user must be ignored and logged, sent=%v logs=%v", ch.sent, logs)
	}

	// 允许写入 + 会话落盘
	ch.incoming = append(ch.incoming, channel.Message{ChatID: "oc_1", UserID: "ou_owner", Text: "y"})
	cAllow := newFakeClient(
		fakeStep{toolCalls: []llm.ToolCall{toolCall("c1", "write_file", map[string]any{"path": "ok.txt", "content": "ok"})}},
		fakeStep{text: "已写入"},
	)
	b.HandleMessage(ctx, ch, cAllow, sessions, channel.Message{
		ChatID: "oc_1", UserID: "ou_owner", Text: "写文件",
	})
	data, err := os.ReadFile(filepath.Join(eng.Config.Workspace, "ok.txt"))
	if err != nil || string(data) != "ok" {
		t.Fatalf("expected ok.txt written, data=%q err=%v", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(memory.SessionDir(eng.Config.StateDir), "feishu-oc_1.json")); err != nil {
		t.Fatalf("expected session saved: %v", err)
	}

	// 中途出错整轮回滚
	before := len(sessions["oc_1"].Messages)
	cErr := newFakeClient(
		fakeStep{toolCalls: []llm.ToolCall{toolCall("c2", "list_dir", map[string]any{"path": "."})}},
		fakeStep{err: errors.New("断网")},
	)
	b.HandleMessage(ctx, ch, cErr, sessions, channel.Message{
		ChatID: "oc_1", UserID: "ou_owner", Text: "列目录",
	})
	if !strings.Contains(ch.sent[len(ch.sent)-1].text, "已撤销") {
		t.Fatalf("expected rollback reply, got %v", ch.sent)
	}
	if len(sessions["oc_1"].Messages) != before {
		t.Fatalf("expected messages rolled back to len %d, got %d", before, len(sessions["oc_1"].Messages))
	}
}

func TestHeartbeatSilent(t *testing.T) {
	eng := newTestEngine(t)
	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.Local)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	// 先用过去时钟写入两条任务，再换回当前时钟模拟到期
	path := filepath.Join(t.TempDir(), "h.json")
	sPast := scheduler.New(path, func() time.Time { return past })
	_, _ = sPast.Add("every 30m", "看 inbox", "oc_1", nil, "heartbeat")
	_, _ = sPast.Add("every 30m", "报个时", "oc_1", nil, "task")
	eng.Scheduler = scheduler.New(path, func() time.Time { return now })

	ch := newFakeChannel()
	b := New(eng, map[string]bool{"ou_1": true})
	b.RunDueTasks(context.Background(), ch, newFakeClient(
		fakeStep{text: scheduler.HeartbeatOK},
		fakeStep{text: "现在是早上"},
	))
	if len(ch.sent) != 1 || !strings.Contains(ch.sent[0].text, "现在是早上") {
		t.Fatalf("expected only non-heartbeat reply sent, got %v", ch.sent)
	}
}

type fakeConfirmChannel struct {
	*fakeChannel
	gotReq channel.ConfirmRequest
	res    channel.ConfirmResult
	err    error
}

func (f *fakeConfirmChannel) RequestConfirm(ctx context.Context, req channel.ConfirmRequest) (channel.ConfirmResult, error) {
	f.gotReq = req
	return f.res, f.err
}

func TestMakeChatAskPrefersConfirmChannel(t *testing.T) {
	ch := &fakeConfirmChannel{
		fakeChannel: newFakeChannel(),
		res:         channel.ConfirmResult{Answer: "y"},
	}
	ask := MakeChatAsk(context.Background(), ch, "oc_9", "ou_9", 5*time.Second)
	ans, note := ask("write_file", map[string]any{"path": "a.txt", "content": "hi"})
	if ans != "y" || note != "" {
		t.Fatalf("expected (y, ''), got (%q, %q)", ans, note)
	}
	if ch.gotReq.ChatID != "oc_9" || ch.gotReq.UserID != "ou_9" || ch.gotReq.ToolName != "write_file" || !ch.gotReq.Rememberable {
		t.Fatalf("unexpected ConfirmRequest: %+v", ch.gotReq)
	}
	if len(ch.sent) != 0 {
		t.Fatalf("should not send fallback text when ConfirmChannel succeeds")
	}
}
