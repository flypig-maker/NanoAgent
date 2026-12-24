package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nanoagent/internal/fsutil"
	"nanoagent/internal/llm"
)

func checkPairing(t *testing.T, messages []llm.Message) {
	t.Helper()
	declared := make(map[string]bool)
	for _, m := range messages {
		if m.Role == "assistant" {
			for _, c := range m.ToolCalls {
				declared[c.ID] = true
			}
		}
		if m.Role == "tool" && !declared[m.ToolCallID] {
			t.Fatalf("orphaned tool message for tool_call_id=%s", m.ToolCallID)
		}
	}
}

func fakeTurn(i int) []llm.Message {
	id := fmt.Sprintf("c%d", i)
	return []llm.Message{
		llm.UserMessage(fmt.Sprintf("任务 %d", i)),
		llm.AssistantMessage("", llm.ToolCall{
			ID:       id,
			Type:     "function",
			Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"a"}`},
		}),
		llm.ToolMessage(id, strings.Repeat("x", 100)),
		llm.AssistantMessage(fmt.Sprintf("完成 %d", i)),
	}
}

func TestTruncateToolResult(t *testing.T) {
	out := TruncateToolResult(strings.Repeat("汉", 10000), MaxToolChars)
	if fsutil.RuneLen(out) >= 4200 || !strings.Contains(out, "省略") {
		t.Fatalf("unexpected truncated output: runeLen=%d", fsutil.RuneLen(out))
	}
	if got := TruncateToolResult("short", MaxToolChars); got != "short" {
		t.Fatalf("expected short unchanged, got %q", got)
	}
}

func TestClearOnlyChangesContentAndKeepsSkill(t *testing.T) {
	msgs := []llm.Message{
		llm.SystemMessage(""),
		llm.ToolMessage("skill-1", "[skill] guide\n正文"),
	}
	for i := 0; i < 5; i++ {
		msgs = append(msgs, fakeTurn(i)...)
	}
	n := len(msgs)
	ClearOldToolResults(msgs, 1)
	if len(msgs) != n {
		t.Fatalf("expected message count %d unchanged, got %d", n, len(msgs))
	}
	if !strings.HasPrefix(msgs[1].Content, "[skill]") {
		t.Fatalf("expected skill result preserved, got %q", msgs[1].Content)
	}
	var tools []string
	for _, m := range msgs[2:] {
		if m.Role == "tool" {
			tools = append(tools, m.Content)
		}
	}
	for i := 0; i < 4; i++ {
		if tools[i] != Placeholder {
			t.Fatalf("expected tool[%d] placeholder, got %q", i, tools[i])
		}
	}
	if tools[4] != strings.Repeat("x", 100) {
		t.Fatalf("expected last tool result preserved")
	}
	checkPairing(t, msgs[2:])
}

func TestSplitForCompactKeepsPairs(t *testing.T) {
	msgs := []llm.Message{llm.SystemMessage("")}
	for i := 0; i < 4; i++ {
		msgs = append(msgs, fakeTurn(i)...)
	}
	old, recent, ok := SplitForCompact(msgs, 2)
	if !ok || len(old) == 0 {
		t.Fatalf("expected valid split")
	}
	if recent[0].Role != "user" || recent[0].Content != "任务 2" {
		t.Fatalf("unexpected recent[0]: %+v", recent[0])
	}
	checkPairing(t, append([]llm.Message{msgs[0]}, recent...))

	if _, _, ok := SplitForCompact(msgs[:5], 2); ok {
		t.Fatalf("expected single turn not to split")
	}
}

func TestSessionRoundTripOutsideWorkspace(t *testing.T) {
	ws := t.TempDir()
	state := t.TempDir()
	msgs := []llm.Message{llm.SystemMessage("s"), llm.UserMessage("你好")}
	if err := SaveSession(state, "t", msgs); err != nil {
		t.Fatalf("save session: %v", err)
	}
	loaded, err := LoadSession(state, "t")
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	if len(loaded) != 2 || loaded[0].Content != "s" || loaded[1].Content != "你好" {
		t.Fatalf("unexpected loaded session: %+v", loaded)
	}
	missing, err := LoadSession(state, "不存在")
	if err != nil || missing != nil {
		t.Fatalf("expected nil for missing session, got %v, %v", missing, err)
	}
	if fsutil.IsRelativeTo(SessionDir(state), ws) {
		t.Fatalf("session dir must live outside workspace")
	}
}

func TestStoreAddReplaceRemoveAndLimit(t *testing.T) {
	store := NewStore(t.TempDir())
	if !strings.Contains(store.Remember("add", "偏好简洁输出", ""), "已更新") {
		t.Fatalf("expected add to succeed")
	}
	if !strings.Contains(store.Remember("add", "项目使用 pnpm", ""), "已更新") {
		t.Fatalf("expected second add to succeed")
	}
	if !strings.HasPrefix(store.Remember("replace", "项目使用 pnpm（禁用 npm）", "pnpm"), "已更新") {
		t.Fatalf("expected replace to succeed")
	}
	entries := store.LoadEntries()
	if len(entries) != 2 || entries[0] != "偏好简洁输出" || entries[1] != "项目使用 pnpm（禁用 npm）" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	if !strings.HasPrefix(store.Remember("remove", "", "偏好"), "已更新") {
		t.Fatalf("expected remove to succeed")
	}
	if !strings.HasPrefix(store.Remember("remove", "", "不存在"), "Error") {
		t.Fatalf("expected error for missing entry")
	}
	if !strings.HasPrefix(store.Remember("add", strings.Repeat("字", 3000), ""), "Error: 超出记忆上限") {
		t.Fatalf("expected limit error")
	}
	entries = store.LoadEntries()
	if len(entries) != 1 || entries[0] != "项目使用 pnpm（禁用 npm）" {
		t.Fatalf("over-limit write must not corrupt memory: %+v", entries)
	}
}

func TestSearchSessions(t *testing.T) {
	state := t.TempDir()
	store := NewStore(state)
	err := SaveSession(state, "old-chat", []llm.Message{
		llm.SystemMessage("s"),
		llm.UserMessage("上次 Redis 连接超时怎么排查的"),
		llm.AssistantMessage("把连接池上限从 10 调到 50，超时就消失了"),
	})
	if err != nil {
		t.Fatalf("save session: %v", err)
	}
	out := store.SearchSessions("连接池 超时")
	if !strings.Contains(out, "old-chat · assistant") || !strings.Contains(out, "50") {
		t.Fatalf("unexpected search output: %q", out)
	}
	if !strings.HasPrefix(store.SearchSessions("完全无关的词"), "没有找到") {
		t.Fatalf("expected not-found message")
	}
}

func TestValidSessionIDAndListSessions(t *testing.T) {
	if !ValidSessionID("web") || !ValidSessionID("web-1234abcd") || !ValidSessionID("feishu_u1") {
		t.Fatalf("expected valid session ids accepted")
	}
	for _, bad := range []string{"", "../evil", "a/b", "a b", "x.json"} {
		if ValidSessionID(bad) {
			t.Fatalf("expected invalid session id %q rejected", bad)
		}
	}

	state := t.TempDir()
	if err := SaveSession(state, "older", []llm.Message{llm.SystemMessage("s"), llm.UserMessage("较早的问题")}); err != nil {
		t.Fatalf("save older: %v", err)
	}
	oldTime := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(filepath.Join(SessionDir(state), "older.json"), oldTime, oldTime)

	if err := SaveSession(state, "newer", []llm.Message{llm.SystemMessage("s"), llm.UserMessage("最新的提问\n第二行")}); err != nil {
		t.Fatalf("save newer: %v", err)
	}
	list, err := ListSessions(state)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	if len(list) != 2 || list[0].ID != "newer" || list[1].ID != "older" {
		t.Fatalf("expected [newer, older], got %+v", list)
	}
	if list[0].Title != "最新的提问" || list[0].MessageCount != 2 {
		t.Fatalf("unexpected newer metadata: %+v", list[0])
	}
}
