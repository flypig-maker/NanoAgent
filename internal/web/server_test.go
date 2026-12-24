package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nanoagent/internal/engine"
	"nanoagent/internal/llm"
	"nanoagent/internal/memory"
)

func newTestWebServer(t *testing.T) (*httptest.Server, *engine.Engine) {
	t.Helper()
	eng := engine.New(engine.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		Model:     "test-model",
		Log:       func(string) {},
	})
	t.Cleanup(eng.Close)

	handler := NewServer(eng, NewDemoClient(0), Options{
		Demo:           true,
		BaseURL:        "https://dashscope.aliyuncs.com/compatible-mode/v1",
		ConfirmTimeout: 5 * time.Second,
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, eng
}

func startSSE(t *testing.T, baseURL string) (<-chan map[string]any, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/events", nil)
	if err != nil {
		cancel()
		t.Fatalf("create sse request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("connect sse: %v", err)
	}
	events := make(chan map[string]any, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer resp.Body.Close()
		defer close(events)
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ev map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
				continue
			}
			select {
			case events <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return events, func() {
		cancel()
		<-done
	}
}

func postJSON(t *testing.T, url string, payload map[string]any) *http.Response {
	t.Helper()
	data, _ := json.Marshal(payload)
	resp, err := http.Post(url, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func TestIndexAndState(t *testing.T) {
	ts, _ := newTestWebServer(t)

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "NanoAgent") {
		t.Fatalf("unexpected GET / response: status=%d", resp.StatusCode)
	}
	for _, want := range []string{"Console", "traceTree", "traceFlow", "inspector", "Trace 树", "流程图", "原始消息"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("GET / HTML missing expected console UI marker %q", want)
		}
	}

	sResp, err := http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	defer sResp.Body.Close()
	var state map[string]any
	if err := json.NewDecoder(sResp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if state["demo"] != true {
		t.Fatalf("expected demo=true, got %#v", state["demo"])
	}
	msgs, ok := state["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("expected 1 initial system message, got %#v", state["messages"])
	}
}

func TestDemoFlowApproveAll(t *testing.T) {
	ts, eng := newTestWebServer(t)
	events, stopSSE := startSSE(t, ts.URL)
	defer stopSSE()

	time.Sleep(50 * time.Millisecond)

	chatResp := postJSON(t, ts.URL+"/api/chat", map[string]any{"text": "写 sysinfo.go 并运行"})
	chatResp.Body.Close()
	if chatResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/chat status=%d", chatResp.StatusCode)
	}

	var confirmed []string
	var doneEvent map[string]any
	deltaCount := 0
	timeout := time.After(15 * time.Second)
	for doneEvent == nil {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("SSE closed before done event")
			}
			switch ev["kind"] {
			case "llm_delta":
				deltaCount++
			case "confirm_request":
				cid, _ := ev["confirm_id"].(string)
				name, _ := ev["name"].(string)
				confirmed = append(confirmed, name)
				cResp := postJSON(t, ts.URL+"/api/confirm", map[string]any{
					"confirm_id": cid,
					"answer":     "y",
					"note":       "",
				})
				cResp.Body.Close()
				if cResp.StatusCode != http.StatusOK {
					t.Fatalf("POST /api/confirm status=%d", cResp.StatusCode)
				}
			case "done":
				doneEvent = ev
			}
		case <-timeout:
			t.Fatalf("timed out waiting for demo flow done event")
		}
	}

	if deltaCount == 0 {
		t.Fatalf("expected llm_delta streaming events during demo flow")
	}
	if len(confirmed) != 2 || confirmed[0] != "write_file" || confirmed[1] != "run_shell" {
		t.Fatalf("expected confirmations [write_file run_shell], got %v", confirmed)
	}
	reply, _ := doneEvent["reply"].(string)
	if !strings.Contains(reply, "NanoAgent Demo Check: ok") {
		t.Fatalf("expected reply to contain NanoAgent Demo Check: ok, got %q", reply)
	}
	if _, err := os.Stat(filepath.Join(eng.Config.Workspace, "sysinfo.go")); err != nil {
		t.Fatalf("expected sysinfo.go created in workspace: %v", err)
	}
}

func TestDemoFlowDenyWriteFile(t *testing.T) {
	ts, eng := newTestWebServer(t)
	events, stopSSE := startSSE(t, ts.URL)
	defer stopSSE()

	time.Sleep(50 * time.Millisecond)

	chatResp := postJSON(t, ts.URL+"/api/chat", map[string]any{"text": "写 sysinfo.go"})
	chatResp.Body.Close()

	sawDenied := false
	var doneEvent map[string]any
	timeout := time.After(10 * time.Second)
	for doneEvent == nil {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("SSE closed before done event")
			}
			switch ev["kind"] {
			case "confirm_request":
				cid, _ := ev["confirm_id"].(string)
				cResp := postJSON(t, ts.URL+"/api/confirm", map[string]any{
					"confirm_id": cid,
					"answer":     "n",
					"note":       "先别写",
				})
				cResp.Body.Close()
			case "tool_result":
				if ev["name"] == "write_file" && ev["denied"] == true {
					sawDenied = true
				}
			case "done":
				doneEvent = ev
			}
		case <-timeout:
			t.Fatalf("timed out waiting for denied flow done event")
		}
	}

	if !sawDenied {
		t.Fatalf("expected denied tool_result for write_file")
	}
	if _, err := os.Stat(filepath.Join(eng.Config.Workspace, "sysinfo.go")); !os.IsNotExist(err) {
		t.Fatalf("sysinfo.go must not exist after denial")
	}
	reply, _ := doneEvent["reply"].(string)
	if !strings.Contains(reply, "拒绝") {
		t.Fatalf("expected polite refusal reply, got %q", reply)
	}
}

func TestResetClearsConversationAndHistory(t *testing.T) {
	ts, _ := newTestWebServer(t)
	events, stopSSE := startSSE(t, ts.URL)
	defer stopSSE()

	time.Sleep(50 * time.Millisecond)

	resetResp := postJSON(t, ts.URL+"/api/reset", map[string]any{})
	resetResp.Body.Close()
	if resetResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/reset status=%d", resetResp.StatusCode)
	}

	timeout := time.After(5 * time.Second)
	gotReset := false
	for !gotReset {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("SSE closed before reset event")
			}
			if ev["kind"] == "reset" {
				gotReset = true
			}
		case <-timeout:
			t.Fatalf("timed out waiting for reset event")
		}
	}

	sResp, err := http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	defer sResp.Body.Close()
	var state map[string]any
	if err := json.NewDecoder(sResp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	msgs, ok := state["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("expected only system message after reset, got %#v", state["messages"])
	}
}

func TestRestoredMessagesExposedAfterRestart(t *testing.T) {
	ws := t.TempDir()
	stateDir := t.TempDir()
	old := []llm.Message{
		llm.SystemMessage("old sys"),
		llm.UserMessage("之前的提问"),
		llm.AssistantMessage("之前的回答"),
	}
	if err := memory.SaveSession(stateDir, "web", old); err != nil {
		t.Fatalf("save old session: %v", err)
	}

	eng := engine.New(engine.Config{
		Workspace: ws,
		StateDir:  stateDir,
		Model:     "test-model",
		Log:       func(string) {},
	})
	t.Cleanup(eng.Close)
	handler := NewServer(eng, NewDemoClient(0), Options{
		Demo:           true,
		ConfirmTimeout: 5 * time.Second,
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	fetchState := func() map[string]any {
		t.Helper()
		resp, err := http.Get(ts.URL + "/api/state")
		if err != nil {
			t.Fatalf("GET /api/state: %v", err)
		}
		defer resp.Body.Close()
		var st map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			t.Fatalf("decode state: %v", err)
		}
		return st
	}

	st1 := fetchState()
	rm1, ok := st1["restored_messages"].([]any)
	if !ok || len(rm1) != 3 {
		t.Fatalf("expected 3 restored_messages on startup, got %#v", st1["restored_messages"])
	}

	events, stopSSE := startSSE(t, ts.URL)
	defer stopSSE()
	time.Sleep(50 * time.Millisecond)

	chatResp := postJSON(t, ts.URL+"/api/chat", map[string]any{"text": "继续"})
	chatResp.Body.Close()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("SSE closed early")
			}
			if ev["kind"] == "confirm_request" {
				cid, _ := ev["confirm_id"].(string)
				cResp := postJSON(t, ts.URL+"/api/confirm", map[string]any{"confirm_id": cid, "answer": "y"})
				cResp.Body.Close()
			} else if ev["kind"] == "done" {
				goto doneTurn
			}
		case <-timeout:
			t.Fatalf("timed out waiting for done")
		}
	}
doneTurn:
	st2 := fetchState()
	rm2 := st2["restored_messages"].([]any)
	msgs2 := st2["messages"].([]any)
	if len(rm2) != 3 {
		t.Fatalf("restored_messages must remain 3 after live turn, got %d", len(rm2))
	}
	if len(msgs2) <= 3 {
		t.Fatalf("expected live messages to grow beyond 3, got %d", len(msgs2))
	}

	resetResp := postJSON(t, ts.URL+"/api/reset", map[string]any{})
	resetResp.Body.Close()
	st3 := fetchState()
	rm3 := st3["restored_messages"].([]any)
	if len(rm3) != 0 {
		t.Fatalf("expected restored_messages cleared after reset, got %#v", st3["restored_messages"])
	}
}

func TestCancelDuringConfirmApproval(t *testing.T) {
	ts, eng := newTestWebServer(t)
	events, stopSSE := startSSE(t, ts.URL)
	defer stopSSE()
	time.Sleep(50 * time.Millisecond)

	chatResp := postJSON(t, ts.URL+"/api/chat", map[string]any{"text": "写 sysinfo.go 并运行"})
	chatResp.Body.Close()

	var doneEvent map[string]any
	timeout := time.After(10 * time.Second)
	for doneEvent == nil {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("SSE closed early")
			}
			switch ev["kind"] {
			case "confirm_request":
				cResp := postJSON(t, ts.URL+"/api/cancel", map[string]any{})
				cResp.Body.Close()
				if cResp.StatusCode != http.StatusOK {
					t.Fatalf("POST /api/cancel status=%d", cResp.StatusCode)
				}
			case "done":
				doneEvent = ev
			}
		case <-timeout:
			t.Fatalf("timed out waiting for cancelled done event")
		}
	}
	if doneEvent["cancelled"] != true {
		t.Fatalf("expected done.cancelled=true, got %#v", doneEvent)
	}
	if _, err := os.Stat(filepath.Join(eng.Config.Workspace, "sysinfo.go")); !os.IsNotExist(err) {
		t.Fatalf("sysinfo.go must not be created after cancel")
	}
}

func TestMultiSessionCRUD(t *testing.T) {
	ts, _ := newTestWebServer(t)
	fetchJSON := func(method, path string, body map[string]any) map[string]any {
		t.Helper()
		var r *http.Response
		var err error
		if method == http.MethodGet {
			r, err = http.Get(ts.URL + path)
		} else {
			r = postJSON(t, ts.URL+path, body)
		}
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("%s %s status=%d", method, path, r.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return out
	}

	created := fetchJSON(http.MethodPost, "/api/sessions", map[string]any{})
	newID, _ := created["session_id"].(string)
	if !strings.HasPrefix(newID, "web-") {
		t.Fatalf("unexpected created session id: %q", newID)
	}

	listed := fetchJSON(http.MethodGet, "/api/sessions", nil)
	if listed["current"] != newID {
		t.Fatalf("expected current=%q, got %#v", newID, listed["current"])
	}

	badResp := postJSON(t, ts.URL+"/api/sessions/select", map[string]any{"id": "../evil"})
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid session id, got %d", badResp.StatusCode)
	}

	sel := fetchJSON(http.MethodPost, "/api/sessions/select", map[string]any{"id": "web"})
	if sel["session_id"] != "web" {
		t.Fatalf("expected switched to web, got %#v", sel["session_id"])
	}

	del := fetchJSON(http.MethodPost, "/api/sessions/delete", map[string]any{"id": newID})
	if del["session_id"] != "web" {
		t.Fatalf("expected to remain on web after deleting other session, got %#v", del["session_id"])
	}
	sessions, _ := del["sessions"].([]any)
	for _, item := range sessions {
		m, _ := item.(map[string]any)
		if m["id"] == newID {
			t.Fatalf("deleted session %q should not remain in list", newID)
		}
	}
}
