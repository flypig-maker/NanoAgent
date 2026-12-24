package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"nanoagent/internal/fsutil"
	"nanoagent/internal/policy"
	"nanoagent/internal/tool"
)

func buildDemoMCPServer(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "demo-mcp-server")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/demo-mcp-server")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build demo-mcp-server: %v\n%s", err, string(out))
	}
	return bin
}

func startDemoServer(t *testing.T, bin string) *tool.MCPServer {
	t.Helper()
	srv, err := tool.StartMCPServer("demo", bin, nil, nil)
	if err != nil {
		t.Fatalf("start mcp server: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func TestMCPHandshakeAndList(t *testing.T) {
	bin := buildDemoMCPServer(t)
	srv := startDemoServer(t, bin)

	info, err := srv.Initialize()
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	serverInfo, _ := info["serverInfo"].(map[string]any)
	if serverInfo["name"] != "demo" {
		t.Fatalf("expected serverInfo.name=demo, got %v", info)
	}
	tools, err := srv.ListTools()
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(tools) != 2 || tools[0].Name != "now" || tools[1].Name != "word_count" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
}

func TestMCPCallTool(t *testing.T) {
	bin := buildDemoMCPServer(t)
	srv := startDemoServer(t, bin)
	if _, err := srv.Initialize(); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	got, err := srv.CallTool("word_count", map[string]any{"text": "你好\n世界"})
	if err != nil {
		t.Fatalf("word_count: %v", err)
	}
	if got != "5 个字符，2 行" {
		t.Fatalf("got %q, want %q", got, "5 个字符，2 行")
	}
	bad, err := srv.CallTool("nope", map[string]any{})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if !strings.HasPrefix(bad, "Error:") {
		t.Fatalf("expected Error: prefix for isError=true, got %q", bad)
	}
}

func TestMCPUnknownMethodRaisesError(t *testing.T) {
	bin := buildDemoMCPServer(t)
	srv := startDemoServer(t, bin)
	if _, err := srv.Initialize(); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	_, err := srv.Request("resources/list", nil)
	var mcpErr *tool.MCPError
	if !errors.As(err, &mcpErr) || mcpErr.Code != -32601 {
		t.Fatalf("expected MCPError(-32601), got %v", err)
	}
}

func TestMCPRegisterAndExecuteThroughRegistry(t *testing.T) {
	bin := buildDemoMCPServer(t)
	srv := startDemoServer(t, bin)
	if _, err := srv.Initialize(); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	e := newTestEngine(t)
	if _, err := e.RegisterMCPServer(srv, map[string]bool{"now": true}); err != nil {
		t.Fatalf("register server: %v", err)
	}
	if !e.Registry.Has("mcp__demo__word_count") {
		t.Fatalf("expected mcp__demo__word_count registered")
	}
	out := e.Registry.Execute(context.Background(), "mcp__demo__word_count", map[string]any{"text": "abc"})
	if out != "3 个字符，1 行" {
		t.Fatalf("got %q, want %q", out, "3 个字符，1 行")
	}
	pm := policy.NewManager(e.Config.Workspace, e.ToolRisk, func(string, map[string]any) (string, string) {
		return "n", ""
	})
	if !pm.Check("mcp__demo__now", map[string]any{}).Allowed {
		t.Fatalf("expected safe MCP tool allowed")
	}
	if pm.Check("mcp__demo__word_count", map[string]any{}).Allowed {
		t.Fatalf("expected non-safe MCP tool to require confirmation")
	}
}

func TestMCPLoadServersFromConfig(t *testing.T) {
	bin := buildDemoMCPServer(t)
	e := newTestEngine(t)
	cfgPath := filepath.Join(e.Config.StateDir, "mcp.json")
	cfg := map[string]any{
		"servers": map[string]any{
			"demo2":  map[string]any{"command": bin},
			"broken": map[string]any{"command": "/no-such-program-nano"},
		},
	}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(cfgPath, data, 0o644); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}
	var logs []string
	e.LoadMCPServers(cfgPath, func(s string) { logs = append(logs, s) })
	defer e.CloseMCPServers()

	if !e.Registry.Has("mcp__demo2__now") {
		t.Fatalf("expected demo2 tool registered")
	}
	foundBroken := false
	for _, l := range logs {
		if strings.Contains(l, "broken 启动失败") {
			foundBroken = true
		}
	}
	if !foundBroken {
		t.Fatalf("expected broken server failure log, got %v", logs)
	}
	if fsutil.IsRelativeTo(e.MCPConfigFile(), e.Config.Workspace) {
		t.Fatalf("mcp.json must live outside workspace")
	}
}

func TestMCPHTTPJSONAndSession(t *testing.T) {
	var (
		mu             sync.Mutex
		gotAuth        []string
		gotSessionIDs  []string
		deletedSession string
	)
	const expectedToken = "Bearer test-secret"
	const sessionID = "sess-123"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		gotSessionIDs = append(gotSessionIDs, r.Header.Get("Mcp-Session-Id"))
		mu.Unlock()

		if r.Method == http.MethodDelete {
			mu.Lock()
			deletedSession = r.Header.Get("Mcp-Session-Id")
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		id, hasID := req["id"]
		if !hasID || id == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		method, _ := req["method"].(string)
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", sessionID)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "http-demo", "version": "1.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "ping", "description": "pong", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "pong"}},
					"isError": false,
				},
			})
		}
	}))
	defer ts.Close()

	srv, err := tool.StartHTTPMCPServer("http-demo", ts.URL, map[string]string{
		"Authorization": expectedToken,
	})
	if err != nil {
		t.Fatalf("start http mcp server: %v", err)
	}
	info, err := srv.Initialize()
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	serverInfo, _ := info["serverInfo"].(map[string]any)
	if serverInfo["name"] != "http-demo" {
		t.Fatalf("unexpected serverInfo: %+v", info)
	}
	out, err := srv.CallTool("ping", nil)
	if err != nil {
		t.Fatalf("call tool: %v", err)
	}
	if out != "pong" {
		t.Fatalf("got %q, want pong", out)
	}
	srv.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(gotAuth) < 4 {
		t.Fatalf("expected at least 4 HTTP requests (init, notify, call, delete), got %d", len(gotAuth))
	}
	for i, auth := range gotAuth {
		if auth != expectedToken {
			t.Fatalf("req %d auth=%q, want %q", i, auth, expectedToken)
		}
	}
	if gotSessionIDs[0] != "" || gotSessionIDs[1] != sessionID || gotSessionIDs[2] != sessionID {
		t.Fatalf("unexpected session IDs: %+v", gotSessionIDs)
	}
	if deletedSession != sessionID {
		t.Fatalf("expected DELETE with session %q, got %q", sessionID, deletedSession)
	}
}

func TestMCPHTTPSSETransport(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		id, hasID := req["id"]
		if !hasID || id == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		method, _ := req["method"].(string)
		var result map[string]any
		switch method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "sse-dbx", "version": "1.0"},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "query", "description": "run read query", "inputSchema": map[string]any{"type": "object"}},
				},
			}
		case "tools/call":
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "rows=2"}},
				"isError": false,
			}
		}
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  result,
		})
		w.Header().Set("Content-Type", "text/event-stream")
		// 先发一条无关 id 的 SSE 消息，验证客户端会跳过不匹配事件。
		_, _ = fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":999,\"result\":{}}\n\n")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", string(payload))
	}))
	defer ts.Close()

	srv, err := tool.StartHTTPMCPServer("sse-dbx", ts.URL, nil)
	if err != nil {
		t.Fatalf("start sse mcp server: %v", err)
	}
	defer srv.Close()

	info, err := srv.Initialize()
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	serverInfo, _ := info["serverInfo"].(map[string]any)
	if serverInfo["name"] != "sse-dbx" {
		t.Fatalf("unexpected serverInfo: %+v", info)
	}
	tools, err := srv.ListTools()
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "query" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
	out, err := srv.CallTool("query", map[string]any{"sql": "SELECT 1"})
	if err != nil {
		t.Fatalf("call tool: %v", err)
	}
	if out != "rows=2" {
		t.Fatalf("got %q, want rows=2", out)
	}
}

func TestMCPLoadHTTPConfigWithEnvExpansion(t *testing.T) {
	t.Setenv("TEST_MCP_TOKEN", "tok-abc-123")
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			gotAuth = auth
		}
		if r.Header.Get("Authorization") != "Bearer tok-abc-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		id, hasID := req["id"]
		if !hasID || id == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req["method"] {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"protocolVersion": "2025-11-25", "serverInfo": map[string]any{"name": "dbx"}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "dbx_query", "description": "ro"},
						{"name": "dbx_execute_query", "description": "rw"},
					},
				},
			})
		}
	}))
	defer ts.Close()

	e := newTestEngine(t)
	cfgPath := filepath.Join(e.Config.StateDir, "mcp.json")
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"dbx": map[string]any{
				"type": "http",
				"url":  ts.URL,
				"headers": map[string]string{
					"Authorization": "Bearer ${TEST_MCP_TOKEN}",
				},
				"safe_tools": []string{"dbx_query"},
			},
		},
	}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(cfgPath, data, 0o644); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}
	e.LoadMCPServers(cfgPath, func(string) {})
	defer e.CloseMCPServers()

	if gotAuth != "Bearer tok-abc-123" {
		t.Fatalf("expected expanded Authorization header, got %q", gotAuth)
	}
	if !e.Registry.Has("mcp__dbx__dbx_query") || !e.Registry.Has("mcp__dbx__dbx_execute_query") {
		t.Fatalf("expected dbx tools registered")
	}
	pm := policy.NewManager(e.Config.Workspace, e.ToolRisk, func(string, map[string]any) (string, string) {
		return "n", ""
	})
	if !pm.Check("mcp__dbx__dbx_query", map[string]any{}).Allowed {
		t.Fatalf("expected safe tool dbx_query allowed")
	}
	if pm.Check("mcp__dbx__dbx_execute_query", map[string]any{}).Allowed {
		t.Fatalf("expected non-safe tool dbx_execute_query to require confirmation")
	}
}

func TestMCPLazyThresholdAndActivation(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		id, hasID := req["id"]
		if !hasID || id == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req["method"] {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"protocolVersion": "2025-11-25", "serverInfo": map[string]any{"name": "big"}},
			})
		case "tools/list":
			tools := make([]map[string]any, 0, 7)
			for i := 1; i <= 7; i++ {
				tools = append(tools, map[string]any{
					"name":        fmt.Sprintf("tool_%d", i),
					"description": fmt.Sprintf("第 %d 个外部工具", i),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"tools": tools},
			})
		case "tools/call":
			params, _ := req["params"].(map[string]any)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "ok:" + fmt.Sprint(params["name"])}},
				},
			})
		}
	}))
	defer ts.Close()

	e := newTestEngine(t)
	cfgPath := filepath.Join(e.Config.StateDir, "mcp.json")
	cfg := map[string]any{
		"servers": map[string]any{
			"big": map[string]any{
				"type":       "http",
				"url":        ts.URL,
				"safe_tools": []string{"tool_1"},
			},
		},
	}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(cfgPath, data, 0o644); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}
	var logs []string
	e.LoadMCPServers(cfgPath, func(s string) { logs = append(logs, s) })
	defer e.CloseMCPServers()

	foundLazyLog := false
	for _, l := range logs {
		if strings.Contains(l, "按需加载") {
			foundLazyLog = true
		}
	}
	if !foundLazyLog {
		t.Fatalf("expected lazy loading log, got %v", logs)
	}

	s := e.NewSession("lazy", SessionOptions{Persist: false})
	if !strings.Contains(s.Messages[0].Content, "按需加载的 MCP 工具") || !strings.Contains(s.Messages[0].Content, "mcp__big__tool_1") {
		t.Fatalf("expected lazy MCP index in system prompt")
	}
	hasTool := func(sess *Session, target string) bool {
		for _, sc := range sess.Schemas() {
			if sc.Function.Name == target {
				return true
			}
		}
		return false
	}
	if hasTool(s, "mcp__big__tool_1") {
		t.Fatalf("lazy tool must not appear in initial Schemas")
	}
	if !hasTool(s, "load_mcp_tools") {
		t.Fatalf("load_mcp_tools must appear when lazy tools exist")
	}

	c := newFakeClient(
		callStep(testToolCall("c1", "mcp__big__tool_1", map[string]any{})),
		callStep(testToolCall("c2", "load_mcp_tools", map[string]any{"names": []string{"mcp__big__tool_1"}})),
		callStep(testToolCall("c3", "mcp__big__tool_1", map[string]any{})),
		textStep("done"),
	)
	out, err := e.Run(context.Background(), s, "测试按需加载", c)
	if err != nil || out != "done" {
		t.Fatalf("run failed: out=%q err=%v", out, err)
	}
	if !strings.Contains(s.Messages[3].Content, "尚未加载") {
		t.Fatalf("expected unactivated call rejected, got %q", s.Messages[3].Content)
	}
	if !strings.Contains(s.Messages[5].Content, "已激活 1 个") {
		t.Fatalf("expected activation message, got %q", s.Messages[5].Content)
	}
	if s.Messages[7].Content != "ok:tool_1" {
		t.Fatalf("expected activated call result ok:tool_1, got %q", s.Messages[7].Content)
	}
	if !hasTool(s, "mcp__big__tool_1") {
		t.Fatalf("activated lazy tool should appear in Schemas")
	}

	// 子 Agent（explore 只读）不能通过 load_mcp_tools 激活写工具 tool_2
	sub := e.NewSession("sub-explore", SessionOptions{
		Persist: false,
		Tools:   e.SubagentToolset("explore"),
		Depth:   1,
	})
	cSub := newFakeClient(
		callStep(testToolCall("sc1", "load_mcp_tools", map[string]any{"names": []string{"mcp__big__tool_2"}})),
		textStep("sub done"),
	)
	if _, err := e.Run(context.Background(), sub, "尝试激活写工具", cSub); err != nil {
		t.Fatalf("sub run failed: %v", err)
	}
	if !strings.Contains(sub.Messages[3].Content, "未获授权") {
		t.Fatalf("explore subagent must not activate confirm tool, got %q", sub.Messages[3].Content)
	}
}
