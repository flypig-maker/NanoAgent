package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

func TestOpenAIClientWithToolsAndReasoningContent(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []struct {
			path string
			auth string
			body map[string]any
		}
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("unmarshal request body: %v", err)
		}

		mu.Lock()
		requests = append(requests, struct {
			path string
			auth string
			body map[string]any
		}{
			path: r.URL.Path,
			auth: r.Header.Get("Authorization"),
			body: body,
		})
		reqNum := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if reqNum == 1 {
			_, _ = w.Write([]byte(`{
				"id": "chatcmpl-1",
				"object": "chat.completion",
				"created": 1700000000,
				"model": "qwen-plus",
				"choices": [{
					"index": 0,
					"finish_reason": "tool_calls",
					"message": {
						"role": "assistant",
						"content": "",
						"reasoning_content": "先调用 read_file 查看内容",
						"tool_calls": [{
							"id": "call_1",
							"type": "function",
							"function": {
								"name": "read_file",
								"arguments": "{\"path\":\"hello.txt\"}"
							}
						}]
					}
				}],
				"usage": {
					"prompt_tokens": 120,
					"completion_tokens": 30,
					"total_tokens": 150
				}
			}`))
			return
		}

		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-2",
			"object": "chat.completion",
			"created": 1700000001,
			"model": "qwen-plus",
			"choices": [{
				"index": 0,
				"finish_reason": "stop",
				"message": {
					"role": "assistant",
					"content": "文件内容是 hello"
				}
			}],
			"usage": {
				"prompt_tokens": 180,
				"completion_tokens": 12,
				"total_tokens": 192
			}
		}`))
	}))
	defer srv.Close()

	client := NewOpenAIClient("test-secret-key", srv.URL+"/v1")
	client.HTTPClient = srv.Client()
	tools := []ToolSchema{{
		Type: "function",
		Function: FunctionSchema{
			Name:        "read_file",
			Description: "读取文件",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
				},
				"required": []string{"path"},
			},
		},
	}}

	// Round 1: model responds with reasoning_content + tool_calls.
	resp1, err := client.Chat(context.Background(), ChatRequest{
		Model: "qwen-plus",
		Messages: []Message{
			SystemMessage("你是助手"),
			UserMessage("读 hello.txt"),
		},
		Tools: tools,
	})
	if err != nil {
		t.Fatalf("round 1 chat failed: %v", err)
	}
	if resp1.Message.ReasoningContent != "先调用 read_file 查看内容" {
		t.Fatalf("unexpected reasoning_content: %q", resp1.Message.ReasoningContent)
	}
	if len(resp1.Message.ToolCalls) != 1 || resp1.Message.ToolCalls[0].ID != "call_1" || resp1.Message.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("unexpected tool_calls: %+v", resp1.Message.ToolCalls)
	}
	if resp1.Usage.PromptTokens != 120 || resp1.Usage.CompletionTokens != 30 || resp1.Usage.TotalTokens != 150 {
		t.Fatalf("unexpected usage: %+v", resp1.Usage)
	}

	// Round 2: send assistant message (including reasoning_content and tool_calls) + tool result back.
	resp2, err := client.Chat(context.Background(), ChatRequest{
		Model: "qwen-plus",
		Messages: []Message{
			SystemMessage("你是助手"),
			UserMessage("读 hello.txt"),
			resp1.Message,
			ToolMessage("call_1", "hello"),
		},
		Tools: tools,
	})
	if err != nil {
		t.Fatalf("round 2 chat failed: %v", err)
	}
	if resp2.Message.Content != "文件内容是 hello" {
		t.Fatalf("unexpected content: %q", resp2.Message.Content)
	}
	if resp2.Usage.PromptTokens != 180 || resp2.Usage.TotalTokens != 192 {
		t.Fatalf("unexpected round 2 usage: %+v", resp2.Usage)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(requests))
	}
	for i, req := range requests {
		if !strings.HasSuffix(req.path, "/v1/chat/completions") {
			t.Fatalf("req %d path = %q, want suffix /v1/chat/completions", i+1, req.path)
		}
		if req.auth != "Bearer test-secret-key" {
			t.Fatalf("req %d auth = %q, want Bearer test-secret-key", i+1, req.auth)
		}
	}

	// Verify tool definition sent in round 1.
	sentTools, ok := requests[0].body["tools"].([]any)
	if !ok || len(sentTools) != 1 {
		t.Fatalf("expected 1 tool in round 1, got %#v", requests[0].body["tools"])
	}

	// Verify reasoning_content and tool_calls preserved in round 2 assistant message.
	sentMsgs, ok := requests[1].body["messages"].([]any)
	if !ok || len(sentMsgs) != 4 {
		t.Fatalf("expected 4 messages in round 2, got %#v", requests[1].body["messages"])
	}
	asstMsg, ok := sentMsgs[2].(map[string]any)
	if !ok {
		t.Fatalf("expected assistant message map, got %#v", sentMsgs[2])
	}
	if asstMsg["reasoning_content"] != "先调用 read_file 查看内容" {
		t.Fatalf("reasoning_content was not sent back in round 2: %#v", asstMsg)
	}
	if asstCalls, ok := asstMsg["tool_calls"].([]any); !ok || len(asstCalls) != 1 {
		t.Fatalf("tool_calls missing in round 2 assistant message: %#v", asstMsg)
	}
	toolMsg, ok := sentMsgs[3].(map[string]any)
	if !ok || toolMsg["role"] != "tool" || toolMsg["tool_call_id"] != "call_1" || toolMsg["content"] != "hello" {
		t.Fatalf("unexpected tool message in round 2: %#v", sentMsgs[3])
	}
}

func TestSystemMessage(t *testing.T) {
	msg1 := SystemMessage("系统提示")
	if msg1.Role != "system" || msg1.Content != "系统提示" {
		t.Fatalf("unexpected system message: %+v", msg1)
	}
	fmt.Fprintf(os.Stdout, "%+v\n", msg1)
}

func TestHeaderTransportPrintsCurl(t *testing.T) {
	var (
		gotBody []byte
		gotAuth string
		logged  string
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	hc := &http.Client{
		Transport: &headerTransport{
			base: srv.Client().Transport,
			headers: map[string]string{
				"Authorization": "Bearer test-token",
			},
			printCurl: true,
			logFn: func(s string) {
				logged = s
			},
		},
	}

	payload := `{"model":"qwen-plus","prompt":"it's a test"}`
	targetURL := srv.URL + "/v1/chat/completions"
	req, err := http.NewRequest(http.MethodPost, targetURL, bytes.NewBufferString(payload))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()

	if gotAuth != "Bearer test-token" {
		t.Fatalf("server got Authorization = %q, want %q", gotAuth, "Bearer test-token")
	}
	if string(gotBody) != payload {
		t.Fatalf("server got body = %q, want %q", string(gotBody), payload)
	}

	for _, want := range []string{
		"curl -X POST '" + targetURL + "'",
		"-H 'Authorization: Bearer test-token'",
		"-H 'Content-Type: application/json'",
		`--data-raw '{"model":"qwen-plus","prompt":"it'\''s a test"}'`,
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("logged curl missing %q:\n%s", want, logged)
		}
	}
}

func TestOpenAIClientStreaming(t *testing.T) {
	var gotStream bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err == nil {
			if s, ok := body["stream"].(bool); ok && s {
				gotStream = true
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"qwen-plus","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"先思考"}}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"qwen-plus","choices":[{"index":0,"delta":{"reasoning_content":"一下"}}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"qwen-plus","choices":[{"index":0,"delta":{"content":"你好"}}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"qwen-plus","choices":[{"index":0,"delta":{"content":"世界"}}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"qwen-plus","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_s1","type":"function","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"qwen-plus","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"a.txt\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"qwen-plus","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":25,"total_tokens":125}}`,
		}
		for _, ch := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", ch)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	client := NewOpenAIClient("test-secret-key", srv.URL+"/v1")
	client.HTTPClient = srv.Client()

	var (
		gotReasoning strings.Builder
		gotContent   strings.Builder
		deltaCount   int
	)
	resp, err := client.ChatStream(context.Background(), ChatRequest{
		Model:    "qwen-plus",
		Messages: []Message{UserMessage("hi")},
	}, func(d StreamDelta) {
		deltaCount++
		gotReasoning.WriteString(d.ReasoningContent)
		gotContent.WriteString(d.Content)
	})
	if err != nil {
		t.Fatalf("ChatStream failed: %v", err)
	}
	if !gotStream {
		t.Fatalf("expected request body stream=true")
	}
	if deltaCount != 4 {
		t.Fatalf("expected 4 text/reasoning deltas, got %d", deltaCount)
	}
	if gotReasoning.String() != "先思考一下" || resp.Message.ReasoningContent != "先思考一下" {
		t.Fatalf("unexpected reasoning: stream=%q resp=%q", gotReasoning.String(), resp.Message.ReasoningContent)
	}
	if gotContent.String() != "你好世界" || resp.Message.Content != "你好世界" {
		t.Fatalf("unexpected content: stream=%q resp=%q", gotContent.String(), resp.Message.Content)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].ID != "call_s1" ||
		resp.Message.ToolCalls[0].Function.Name != "read_file" ||
		resp.Message.ToolCalls[0].Function.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("unexpected tool_calls: %+v", resp.Message.ToolCalls)
	}
	if resp.Usage.PromptTokens != 100 || resp.Usage.CompletionTokens != 25 || resp.Usage.TotalTokens != 125 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}
