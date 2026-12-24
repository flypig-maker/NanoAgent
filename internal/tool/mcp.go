// 手写最小 MCP 客户端（支持 stdio 与 Streamable HTTP 两种传输，零外部 SDK）。
package tool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"nanoagent/internal/fsutil"
)

const (
	MCPProtocolVersion = "2025-11-25"
	MCPTimeout         = 30 * time.Second
	MCPHTTPTimeout     = 60 * time.Second
	LazyMCPThreshold   = 5
	mcpMaxResponseSize = 8 * 1024 * 1024
)

var envPlaceholderRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandBracedEnv 仅展开 ${NAME} 占位符；未设置的变量保持原样，避免误伤密码中的裸 $。
func expandBracedEnv(s string) string {
	return envPlaceholderRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := envPlaceholderRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		if val, ok := os.LookupEnv(sub[1]); ok {
			return val
		}
		return match
	})
}

// MCPError 表示 MCP 服务端返回的 JSON-RPC 错误或传输层超时/退出错误。
type MCPError struct {
	Code    int
	Message string
}

func (e *MCPError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("%d: %s", e.Code, e.Message)
	}
	return e.Message
}

type readLineResult struct {
	line []byte
	err  error
}

// MCPTool 描述 MCP 服务器通过 tools/list 暴露的工具。
type MCPTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// MCPServerConfig 描述 mcp.json 中的单个服务器配置项。
type MCPServerConfig struct {
	Type      string            `json:"type,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	SafeTools []string          `json:"safe_tools,omitempty"`
	Lazy      *bool             `json:"lazy,omitempty"`
}

// ShouldLazy 决定该服务器工具是否按需加载：显式配置优先，否则超过 LazyMCPThreshold 自动启用。
func (c MCPServerConfig) ShouldLazy(toolCount int) bool {
	if c.Lazy != nil {
		return *c.Lazy
	}
	return toolCount > LazyMCPThreshold
}

// IsHTTP 判断该配置项是否使用 Streamable HTTP 传输。
func (c MCPServerConfig) IsHTTP() bool {
	switch strings.ToLower(strings.TrimSpace(c.Type)) {
	case "http", "streamable-http", "streamable_http":
		return true
	case "":
		return strings.TrimSpace(c.URL) != ""
	default:
		return false
	}
}

// MCPConfig 描述 mcp.json 顶层结构，兼容 "servers" 与 "mcpServers" 两种键名。
type MCPConfig struct {
	Servers    map[string]MCPServerConfig `json:"servers"`
	MCPServers map[string]MCPServerConfig `json:"mcpServers"`
}

// LoadMCPConfig 读取并解析 mcp.json 配置文件，合并 mcpServers 并展开 ${ENV_VAR} 占位符。
func LoadMCPConfig(path string) (MCPConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return MCPConfig{}, err
	}
	var cfg MCPConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return MCPConfig{}, err
	}
	if cfg.Servers == nil {
		cfg.Servers = make(map[string]MCPServerConfig)
	}
	for name, spec := range cfg.MCPServers {
		if _, exists := cfg.Servers[name]; !exists {
			cfg.Servers[name] = spec
		}
	}
	for name, spec := range cfg.Servers {
		spec.URL = expandBracedEnv(spec.URL)
		if len(spec.Headers) > 0 {
			expanded := make(map[string]string, len(spec.Headers))
			for k, v := range spec.Headers {
				expanded[k] = expandBracedEnv(v)
			}
			spec.Headers = expanded
		}
		if len(spec.Env) > 0 {
			expanded := make(map[string]string, len(spec.Env))
			for k, v := range spec.Env {
				expanded[k] = expandBracedEnv(v)
			}
			spec.Env = expanded
		}
		cfg.Servers[name] = spec
	}
	return cfg, nil
}

// MCPServer 封装一个通过 stdio 或 Streamable HTTP 通信的 MCP 客户端连接。
// stdio 模式采用单一后台 reader goroutine + chan + select 超时，防止请求超时导致 goroutine 泄漏。
type MCPServer struct {
	Name string

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan readLineResult
	done   chan struct{}
	closed bool

	httpURL     string
	httpHeaders map[string]string
	httpClient  *http.Client
	sessionID   string

	mu     sync.Mutex
	nextID int
}

// StartHTTPMCPServer 创建面向 Streamable HTTP 端点的 MCP 客户端（无子进程）。
func StartHTTPMCPServer(name, endpoint string, headers map[string]string) (*MCPServer, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil, fmt.Errorf("start http mcp server %s: url is empty", name)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("start http mcp server %s: invalid url %q", name, endpoint)
	}
	hdrs := make(map[string]string, len(headers))
	for k, v := range headers {
		hdrs[k] = v
	}
	return &MCPServer{
		Name:        name,
		httpURL:     endpoint,
		httpHeaders: hdrs,
		httpClient:  &http.Client{Timeout: MCPHTTPTimeout},
	}, nil
}

// StartMCPServer 启动 MCP 子进程并开启后台按行读取 stdout 的 goroutine。
func StartMCPServer(name, command string, args []string, extraEnv map[string]string) (*MCPServer, error) {
	cmd := exec.Command(command, args...)
	cmd.Stderr = io.Discard
	if len(extraEnv) > 0 {
		env := os.Environ()
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("open stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start mcp server %s: %w", name, err)
	}

	s := &MCPServer{
		Name:  name,
		cmd:   cmd,
		stdin: stdin,
		lines: make(chan readLineResult, 16),
		done:  make(chan struct{}),
	}

	go func() {
		defer close(s.lines)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			cp := append([]byte(nil), scanner.Bytes()...)
			select {
			case s.lines <- readLineResult{line: cp}:
			case <-s.done:
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case s.lines <- readLineResult{err: err}:
			case <-s.done:
			}
		}
	}()

	return s, nil
}

func (s *MCPServer) sendLocked(msg map[string]any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = s.stdin.Write(data)
	return err
}

func (s *MCPServer) readLineLocked(ctx context.Context, timeout time.Duration) ([]byte, error) {
	if timeout <= 0 {
		timeout = MCPTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return nil, &MCPError{Message: fmt.Sprintf("MCP 服务器 %s 请求已取消: %v", s.Name, ctx.Err())}
	case res, ok := <-s.lines:
		if !ok {
			return nil, &MCPError{Message: fmt.Sprintf("MCP 服务器 %s 没有响应或已退出", s.Name)}
		}
		if res.err != nil {
			return nil, &MCPError{Message: fmt.Sprintf("MCP 服务器 %s 读取失败: %v", s.Name, res.err)}
		}
		if len(res.line) == 0 {
			return nil, &MCPError{Message: fmt.Sprintf("MCP 服务器 %s 没有响应或已退出", s.Name)}
		}
		return res.line, nil
	case <-timer.C:
		return nil, &MCPError{Message: fmt.Sprintf("MCP 服务器 %s 没有响应或已退出", s.Name)}
	}
}

func parseJSONRPCResponse(line []byte, rid int) (json.RawMessage, bool, error) {
	var env struct {
		ID     *int            `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return nil, false, &MCPError{Message: fmt.Sprintf("解析 MCP 响应失败: %v", err)}
	}
	if env.ID == nil || *env.ID != rid {
		return nil, false, nil
	}
	if env.Error != nil {
		return nil, true, &MCPError{Code: env.Error.Code, Message: env.Error.Message}
	}
	return env.Result, true, nil
}

func (s *MCPServer) applyHTTPHeaders(req *http.Request, sessionID string) {
	for k, v := range s.httpHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
}

func (s *MCPServer) requestHTTP(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, &MCPError{Message: fmt.Sprintf("MCP 服务器 %s 已关闭", s.Name)}
	}
	s.nextID++
	rid := s.nextID
	sid := s.sessionID
	s.mu.Unlock()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      rid,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, &MCPError{Message: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.httpURL, bytes.NewReader(body))
	if err != nil {
		return nil, &MCPError{Message: err.Error()}
	}
	s.applyHTTPHeaders(req, sid)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, &MCPError{Message: fmt.Sprintf("MCP HTTP 请求失败: %v", err)}
	}
	defer resp.Body.Close()

	if newSID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); newSID != "" {
		s.mu.Lock()
		s.sessionID = newSID
		s.mu.Unlock()
	}

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		msg := strings.TrimSpace(string(errBody))
		if msg == "" {
			msg = resp.Status
		}
		return nil, &MCPError{Code: resp.StatusCode, Message: fmt.Sprintf("MCP HTTP %d: %s", resp.StatusCode, msg)}
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 64*1024), mcpMaxResponseSize)
		var dataLines []string
		dispatch := func() (json.RawMessage, bool, error) {
			if len(dataLines) == 0 {
				return nil, false, nil
			}
			payload := strings.Join(dataLines, "\n")
			dataLines = dataLines[:0]
			return parseJSONRPCResponse([]byte(payload), rid)
		}
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				res, matched, err := dispatch()
				if err != nil {
					return nil, err
				}
				if matched {
					return res, nil
				}
				continue
			}
			if strings.HasPrefix(line, "data:") {
				val := strings.TrimPrefix(line, "data:")
				val = strings.TrimPrefix(val, " ")
				dataLines = append(dataLines, val)
			}
		}
		if err := scanner.Err(); err != nil {
			return nil, &MCPError{Message: fmt.Sprintf("MCP SSE 读取失败: %v", err)}
		}
		if res, matched, err := dispatch(); err != nil {
			return nil, err
		} else if matched {
			return res, nil
		}
		return nil, &MCPError{Message: fmt.Sprintf("MCP 服务器 %s 未返回匹配响应", s.Name)}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, mcpMaxResponseSize))
	if err != nil {
		return nil, &MCPError{Message: fmt.Sprintf("读取 MCP HTTP 响应失败: %v", err)}
	}
	res, matched, err := parseJSONRPCResponse(raw, rid)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, &MCPError{Message: fmt.Sprintf("MCP 服务器 %s 未返回匹配响应", s.Name)}
	}
	return res, nil
}

func (s *MCPServer) notifyHTTP(method string, params map[string]any) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return &MCPError{Message: fmt.Sprintf("MCP 服务器 %s 已关闭", s.Name)}
	}
	sid := s.sessionID
	s.mu.Unlock()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return &MCPError{Message: err.Error()}
	}
	req, err := http.NewRequest(http.MethodPost, s.httpURL, bytes.NewReader(body))
	if err != nil {
		return &MCPError{Message: err.Error()}
	}
	s.applyHTTPHeaders(req, sid)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return &MCPError{Message: fmt.Sprintf("MCP HTTP 通知失败: %v", err)}
	}
	defer resp.Body.Close()

	if newSID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); newSID != "" {
		s.mu.Lock()
		s.sessionID = newSID
		s.mu.Unlock()
	}

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		msg := strings.TrimSpace(string(errBody))
		if msg == "" {
			msg = resp.Status
		}
		return &MCPError{Code: resp.StatusCode, Message: fmt.Sprintf("MCP HTTP %d: %s", resp.StatusCode, msg)}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return nil
}

// RequestContext 发送带上下文取消控制的 JSON-RPC 2.0 请求并等待匹配 id 的响应。
func (s *MCPServer) RequestContext(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if params == nil {
		params = map[string]any{}
	}
	if s.httpURL != "" {
		return s.requestHTTP(ctx, method, params)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextID++
	rid := s.nextID
	if err := s.sendLocked(map[string]any{
		"jsonrpc": "2.0",
		"id":      rid,
		"method":  method,
		"params":  params,
	}); err != nil {
		return nil, &MCPError{Message: err.Error()}
	}

	for {
		line, err := s.readLineLocked(ctx, MCPTimeout)
		if err != nil {
			return nil, err
		}
		res, matched, err := parseJSONRPCResponse(line, rid)
		if err != nil {
			return nil, err
		}
		if matched {
			return res, nil
		}
	}
}

// Request 发送 JSON-RPC 2.0 请求并等待匹配 id 的响应。
func (s *MCPServer) Request(method string, params map[string]any) (json.RawMessage, error) {
	return s.RequestContext(context.Background(), method, params)
}

// Notify 发送 JSON-RPC 2.0 通知（无 id，不等待回复）。
func (s *MCPServer) Notify(method string, params map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	if s.httpURL != "" {
		return s.notifyHTTP(method, params)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sendLocked(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

// Initialize 完成 MCP 协议握手并发送 notifications/initialized 通知。
func (s *MCPServer) Initialize() (map[string]any, error) {
	raw, err := s.Request("initialize", map[string]any{
		"protocolVersion": MCPProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "NanoAgent", "version": "1.0"},
	})
	if err != nil {
		return nil, err
	}
	if err := s.Notify("notifications/initialized", nil); err != nil {
		return nil, err
	}
	var info map[string]any
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	return info, nil
}

// ListTools 分页拉取 MCP 服务器提供的全部工具定义。
func (s *MCPServer) ListTools() ([]MCPTool, error) {
	var all []MCPTool
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := s.Request("tools/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tools      []MCPTool `json:"tools"`
			NextCursor string    `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Tools...)
		if page.NextCursor == "" {
			return all, nil
		}
		cursor = page.NextCursor
	}
}

// CallToolContext 使用可取消上下文调用远端 MCP 工具并合并文本内容块。
func (s *MCPServer) CallToolContext(ctx context.Context, toolName string, arguments map[string]any) (string, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	raw, err := s.RequestContext(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": arguments,
	})
	if err != nil {
		return "", err
	}
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	parts := make([]string, 0, len(res.Content))
	for _, b := range res.Content {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		} else {
			parts = append(parts, fmt.Sprintf("[%s 内容，已省略]", b.Type))
		}
	}
	text := strings.Join(parts, "\n")
	if text == "" && len(res.StructuredContent) > 0 {
		text = string(res.StructuredContent)
	}
	if text == "" {
		text = "(空结果)"
	}
	if res.IsError {
		return "Error: " + text, nil
	}
	return text, nil
}

// CallTool 调用远端 MCP 工具并合并文本内容块。
func (s *MCPServer) CallTool(toolName string, arguments map[string]any) (string, error) {
	return s.CallToolContext(context.Background(), toolName, arguments)
}

// Close 关闭 MCP 连接：HTTP 模式尽力发送 DELETE 结束会话；stdio 模式先关 stdin 再最多等 3 秒。
func (s *MCPServer) Close() {
	if s.httpURL != "" {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		s.closed = true
		sid := s.sessionID
		endpoint := s.httpURL
		headers := make(map[string]string, len(s.httpHeaders))
		for k, v := range s.httpHeaders {
			headers[k] = v
		}
		s.mu.Unlock()

		if sid != "" {
			req, err := http.NewRequest(http.MethodDelete, endpoint, nil)
			if err == nil {
				for k, v := range headers {
					req.Header.Set(k, v)
				}
				req.Header.Set("Mcp-Session-Id", sid)
				c := &http.Client{Timeout: 2 * time.Second}
				if resp, err := c.Do(req); err == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
				}
			}
		}
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.done)
	_ = s.stdin.Close()
	s.mu.Unlock()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- s.cmd.Wait()
	}()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		<-waitDone
	}
}

// RegisterMCPTools 将给定的 MCP 工具列表按 mcp__<server>__<tool> 注册到 reg，
// 并对 safeTools 白名单中的工具回调 onSafe。
func RegisterMCPTools(reg *Registry, server *MCPServer, tools []MCPTool, safeTools map[string]bool, onSafe func(fullName string)) int {
	for _, t := range tools {
		full := fmt.Sprintf("mcp__%s__%s", server.Name, t.Name)
		desc := fsutil.TruncateRunes(t.Description, 1000)
		schema := t.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		toolName := t.Name
		srv := server
		reg.Register(
			full,
			fmt.Sprintf("[MCP:%s] %s", srv.Name, desc),
			schema,
			func(ctx context.Context, args map[string]any) (string, error) {
				return srv.CallToolContext(ctx, toolName, args)
			},
		)
		if safeTools[toolName] && onSafe != nil {
			onSafe(full)
		}
	}
	return len(tools)
}

// RegisterMCPServer 拉取并注册 server 的全部工具到 reg。
func RegisterMCPServer(reg *Registry, server *MCPServer, safeTools map[string]bool, onSafe func(fullName string)) (int, error) {
	tools, err := server.ListTools()
	if err != nil {
		return 0, err
	}
	return RegisterMCPTools(reg, server, tools, safeTools, onSafe), nil
}
