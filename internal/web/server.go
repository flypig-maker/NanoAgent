// 本地 Web 调试控制台后端：内嵌单页前端 + SSE 实时事件流 + 浏览器审批弹窗。
package web

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"nanoagent/internal/engine"
	"nanoagent/internal/llm"
	"nanoagent/internal/memory"
	"nanoagent/internal/policy"
)

//go:embed index.html
var indexHTML []byte

// DefaultConfirmTimeout 是等待浏览器确认弹窗响应的默认超时时间。
const DefaultConfirmTimeout = 600 * time.Second

// Options 配置 Web 调试端服务参数。
type Options struct {
	Demo           bool
	BaseURL        string
	ConfirmTimeout time.Duration
	DemoDelay      time.Duration
}

type confirmReply struct {
	answer string
	note   string
}

type stateSnapshot struct {
	Messages     []llm.Message     `json:"messages"`
	PromptTokens int               `json:"prompt_tokens"`
	Plan         []engine.PlanStep `json:"plan"`
	Mode         string            `json:"mode"`
}

func clonePlan(src []engine.PlanStep) []engine.PlanStep {
	if src == nil {
		return []engine.PlanStep{}
	}
	dst := make([]engine.PlanStep, len(src))
	copy(dst, src)
	return dst
}

func randomConfirmID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
}

// Server 实现 http.Handler，暴露静态页面、控制接口与 SSE 事件流。
type Server struct {
	eng       *engine.Engine
	client    llm.Client
	opts      Options
	sessionID string
	session   *engine.Session

	evMu        sync.Mutex
	history     []map[string]any
	subscribers map[chan map[string]any]struct{}
	nextID      int64

	confirmMu sync.Mutex
	pending   map[string]chan confirmReply

	snapMu           sync.RWMutex
	lastSnap         stateSnapshot
	restoredMessages []llm.Message // 服务启动或切换会话时从磁盘恢复的历史消息，避免刷新页面时与 SSE 实时事件重复

	busyMu    sync.Mutex
	busy      bool
	runCancel context.CancelFunc
	cancelCh  chan struct{}
	canceled  bool
}

// NewServer 将 tracingClient、工具观测钩子和浏览器审批回调接入 eng。
func NewServer(eng *engine.Engine, client llm.Client, opts Options) *Server {
	if opts.ConfirmTimeout <= 0 {
		opts.ConfirmTimeout = DefaultConfirmTimeout
	}
	if opts.BaseURL == "" {
		opts.BaseURL = llm.DefaultBaseURL
	}
	s := &Server{
		eng:         eng,
		opts:        opts,
		subscribers: make(map[chan map[string]any]struct{}),
		pending:     make(map[string]chan confirmReply),
	}

	s.client = &tracingClient{server: s, inner: client}

	eng.OnToolStart = func(ctx context.Context, call llm.ToolCall) {
		name, depth := engine.CurrentSessionInfo(ctx)
		s.emit("tool_start", map[string]any{
			"call_id":   call.ID,
			"name":      call.Function.Name,
			"arguments": call.Function.Arguments,
			"session":   name,
			"depth":     depth,
		})
	}
	eng.OnToolEnd = func(ctx context.Context, call llm.ToolCall, result string, denied bool) {
		name, depth := engine.CurrentSessionInfo(ctx)
		s.emit("tool_result", map[string]any{
			"call_id": call.ID,
			"name":    call.Function.Name,
			"result":  result,
			"denied":  denied,
			"session": name,
			"depth":   depth,
		})
	}

	s.sessionID = "web"
	s.newSession("web")
	return s
}

func (s *Server) newSession(id string) *engine.Session {
	if id == "" {
		id = "web"
	}
	sess := s.eng.NewSession(id, engine.SessionOptions{
		Ask:     s.webAsk,
		Persist: true,
	})
	s.sessionID = id
	s.session = sess
	s.snapMu.Lock()
	if len(sess.Messages) > 1 {
		s.restoredMessages = memory.CloneMessages(sess.Messages)
	} else {
		s.restoredMessages = nil
	}
	s.snapMu.Unlock()
	s.updateSnapshot(sess.Messages, sess.PromptTokens, sess.Plan, sess.Perms.Mode())
	return sess
}

func (s *Server) listSessions() []memory.SessionInfo {
	list, err := memory.ListSessions(s.eng.Config.StateDir)
	if err != nil {
		list = []memory.SessionInfo{}
	}
	cur := s.sessionID
	found := false
	for _, info := range list {
		if info.ID == cur {
			found = true
			break
		}
	}
	if !found && cur != "" {
		snap := s.snapshot()
		entry := memory.SessionInfo{
			ID:           cur,
			Title:        "新会话",
			MessageCount: len(snap.Messages),
			UpdatedAt:    time.Now().Unix(),
		}
		list = append([]memory.SessionInfo{entry}, list...)
	}
	return list
}

func (s *Server) switchSession(id string) {
	sess := s.newSession(id)
	restored := s.restored()
	snap := s.snapshot()
	sessions := s.listSessions()

	s.evMu.Lock()
	s.history = nil
	s.evMu.Unlock()

	s.emit("session_switched", map[string]any{
		"session_id":        sess.Name,
		"sessions":          sessions,
		"messages":          snap.Messages,
		"restored_messages": restored,
		"prompt_tokens":     snap.PromptTokens,
		"plan":              snap.Plan,
		"mode":              snap.Mode,
	})
}

func (s *Server) restored() []llm.Message {
	s.snapMu.RLock()
	defer s.snapMu.RUnlock()
	if len(s.restoredMessages) == 0 {
		return []llm.Message{}
	}
	return memory.CloneMessages(s.restoredMessages)
}

func (s *Server) updateSnapshot(messages []llm.Message, promptTokens int, plan []engine.PlanStep, mode string) {
	cloned := memory.CloneMessages(messages)
	if cloned == nil {
		cloned = []llm.Message{}
	}
	s.snapMu.Lock()
	s.lastSnap = stateSnapshot{
		Messages:     cloned,
		PromptTokens: promptTokens,
		Plan:         clonePlan(plan),
		Mode:         mode,
	}
	s.snapMu.Unlock()
}

func (s *Server) snapshot() stateSnapshot {
	s.snapMu.RLock()
	defer s.snapMu.RUnlock()
	cloned := memory.CloneMessages(s.lastSnap.Messages)
	if cloned == nil {
		cloned = []llm.Message{}
	}
	return stateSnapshot{
		Messages:     cloned,
		PromptTokens: s.lastSnap.PromptTokens,
		Plan:         clonePlan(s.lastSnap.Plan),
		Mode:         s.lastSnap.Mode,
	}
}

func (s *Server) info() map[string]any {
	model := s.eng.Config.Model
	if s.opts.Demo {
		model = "demo（脚本化模拟模型）"
	}
	return map[string]any{
		"model":     model,
		"workspace": s.eng.Config.Workspace,
		"demo":      s.opts.Demo,
		"base_url":  s.opts.BaseURL,
	}
}

func (s *Server) isBusy() bool {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	return s.busy
}

func (s *Server) tryStartBusy() bool {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	if s.busy {
		return false
	}
	s.busy = true
	return true
}

func (s *Server) endBusy() {
	s.busyMu.Lock()
	s.busy = false
	s.runCancel = nil
	s.cancelCh = nil
	s.canceled = false
	s.busyMu.Unlock()
}

func (s *Server) beginRunContext() (context.Context, context.CancelFunc, chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan struct{})
	s.busyMu.Lock()
	s.runCancel = cancel
	s.cancelCh = ch
	s.canceled = false
	s.busyMu.Unlock()
	return ctx, cancel, ch
}

func (s *Server) cancelActiveRun() bool {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	if !s.busy || s.runCancel == nil {
		return false
	}
	if !s.canceled {
		s.canceled = true
		s.runCancel()
		if s.cancelCh != nil {
			close(s.cancelCh)
		}
	}
	return true
}

func (s *Server) currentCancelCh() <-chan struct{} {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	return s.cancelCh
}

func (s *Server) emit(kind string, data map[string]any) {
	ev := make(map[string]any, len(data)+3)
	for k, v := range data {
		ev[k] = v
	}
	s.evMu.Lock()
	s.nextID++
	ev["id"] = s.nextID
	ev["kind"] = kind
	ev["t"] = float64(time.Now().UnixNano()) / 1e9
	s.history = append(s.history, ev)
	subs := make([]chan map[string]any, 0, len(s.subscribers))
	for ch := range s.subscribers {
		subs = append(subs, ch)
	}
	s.evMu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (s *Server) webAsk(name string, args map[string]any) (string, string) {
	cid := randomConfirmID()
	ch := make(chan confirmReply, 1)

	s.confirmMu.Lock()
	s.pending[cid] = ch
	s.confirmMu.Unlock()

	s.emit("confirm_request", map[string]any{
		"confirm_id":   cid,
		"name":         name,
		"args":         args,
		"rendered":     policy.RenderCall(name, args, 400),
		"rememberable": policy.Rememberable[name],
		"session":      "web",
		"depth":        0,
	})

	reply := confirmReply{answer: "n", note: "等待确认超时"}
	timer := time.NewTimer(s.opts.ConfirmTimeout)
	defer timer.Stop()
	cancelCh := s.currentCancelCh()

	select {
	case r := <-ch:
		reply = r
	case <-cancelCh:
		reply = confirmReply{answer: "n", note: "任务已取消"}
	case <-timer.C:
	}

	s.confirmMu.Lock()
	delete(s.pending, cid)
	s.confirmMu.Unlock()

	s.emit("confirm_result", map[string]any{
		"confirm_id": cid,
		"answer":     reply.answer,
		"note":       reply.note,
	})
	return reply.answer, reply.note
}

type tracingClient struct {
	server *Server
	inner  llm.Client
}

var _ llm.StreamClient = (*tracingClient)(nil)

func (t *tracingClient) prepareRequest(ctx context.Context, req llm.ChatRequest) (sessName string, depth int, purpose string) {
	sessName, depth = engine.CurrentSessionInfo(ctx)
	purpose = "step"
	if len(req.Tools) == 0 {
		purpose = "summary"
	}
	if depth == 0 && purpose == "step" {
		snap := t.server.snapshot()
		t.server.updateSnapshot(req.Messages, snap.PromptTokens, snap.Plan, snap.Mode)
	}
	t.server.emit("llm_request", map[string]any{
		"purpose":  purpose,
		"model":    req.Model,
		"messages": memory.CloneMessages(req.Messages),
		"session":  sessName,
		"depth":    depth,
	})
	return sessName, depth, purpose
}

func (t *tracingClient) emitResponse(sessName string, depth int, purpose string, start time.Time, resp llm.ChatResponse) {
	calls := make([]map[string]any, 0, len(resp.Message.ToolCalls))
	for _, c := range resp.Message.ToolCalls {
		calls = append(calls, map[string]any{
			"id":        c.ID,
			"name":      c.Function.Name,
			"arguments": c.Function.Arguments,
		})
	}
	secs := float64(time.Since(start).Milliseconds()) / 1000.0
	t.server.emit("llm_response", map[string]any{
		"purpose":           purpose,
		"seconds":           secs,
		"content":           resp.Message.Content,
		"reasoning":         resp.Message.ReasoningContent,
		"tool_calls":        calls,
		"prompt_tokens":     resp.Usage.PromptTokens,
		"completion_tokens": resp.Usage.CompletionTokens,
		"session":           sessName,
		"depth":             depth,
	})
}

func (t *tracingClient) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	sessName, depth, purpose := t.prepareRequest(ctx, req)

	start := time.Now()
	resp, err := t.inner.Chat(ctx, req)
	if err != nil {
		t.server.emit("error", map[string]any{
			"message": fmt.Sprintf("模型调用失败：%v", err),
		})
		return llm.ChatResponse{}, err
	}
	t.emitResponse(sessName, depth, purpose, start, resp)
	return resp, nil
}

func (t *tracingClient) ChatStream(ctx context.Context, req llm.ChatRequest, onDelta func(llm.StreamDelta)) (llm.ChatResponse, error) {
	inner, ok := t.inner.(llm.StreamClient)
	if !ok {
		return t.Chat(ctx, req)
	}
	sessName, depth, purpose := t.prepareRequest(ctx, req)

	start := time.Now()
	resp, err := inner.ChatStream(ctx, req, func(d llm.StreamDelta) {
		if purpose == "step" {
			t.server.emit("llm_delta", map[string]any{
				"content":   d.Content,
				"reasoning": d.ReasoningContent,
				"session":   sessName,
				"depth":     depth,
			})
		}
		if onDelta != nil {
			onDelta(d)
		}
	})
	if err != nil {
		t.server.emit("error", map[string]any{
			"message": fmt.Sprintf("模型调用失败：%v", err),
		})
		return llm.ChatResponse{}, err
	}
	t.emitResponse(sessName, depth, purpose, start, resp)
	return resp, nil
}

func (s *Server) runTurn(text string) {
	runCtx, cancel, _ := s.beginRunContext()
	defer cancel()
	defer s.endBusy()

	sess := s.session
	if strings.HasPrefix(text, "/plan ") {
		text = engine.EnterPlanMode(sess, strings.TrimPrefix(text, "/plan "))
	}
	s.emit("user", map[string]any{"text": text})

	reply, err := s.eng.Run(
		runCtx,
		sess,
		text,
		s.client,
		engine.WithLog(func(msg string) {
			s.emit("log", map[string]any{"text": msg})
		}),
		engine.WithDelta(func(llm.StreamDelta) {}),
	)
	cancelled := false
	if err != nil {
		if errors.Is(err, context.Canceled) {
			cancelled = true
		} else {
			s.emit("error", map[string]any{"message": err.Error()})
		}
		reply = ""
	}

	_ = sess.Save()
	s.updateSnapshot(sess.Messages, sess.PromptTokens, sess.Plan, sess.Perms.Mode())
	snap := s.snapshot()
	s.emit("done", map[string]any{
		"reply":         reply,
		"cancelled":     cancelled,
		"messages":      snap.Messages,
		"prompt_tokens": snap.PromptTokens,
		"plan":          snap.Plan,
		"mode":          snap.Mode,
		"sessions":      s.listSessions(),
		"session_id":    s.sessionID,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func readJSONBody(r *http.Request, dst any) error {
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

// ServeHTTP 分发 Web 控制台全部 HTTP 路由。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		switch {
		case r.URL.Path == "/" || r.URL.Path == "/index.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(indexHTML)
		case r.URL.Path == "/api/state":
			resp := s.info()
			snap := s.snapshot()
			resp["session_id"] = s.sessionID
			resp["sessions"] = s.listSessions()
			resp["messages"] = snap.Messages
			resp["restored_messages"] = s.restored()
			resp["prompt_tokens"] = snap.PromptTokens
			resp["plan"] = snap.Plan
			resp["mode"] = snap.Mode
			resp["busy"] = s.isBusy()
			writeJSON(w, http.StatusOK, resp)
		case r.URL.Path == "/api/sessions":
			writeJSON(w, http.StatusOK, map[string]any{
				"current":  s.sessionID,
				"sessions": s.listSessions(),
			})
		case strings.HasPrefix(r.URL.Path, "/api/events"):
			s.serveEvents(w, r)
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		}
	case http.MethodPost:
		switch r.URL.Path {
		case "/api/chat":
			var body struct {
				Text string `json:"text"`
			}
			if err := readJSONBody(r, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON"})
				return
			}
			text := strings.TrimSpace(body.Text)
			if text == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "空消息"})
				return
			}
			if !s.tryStartBusy() {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "Agent 正在运行中，请稍候"})
				return
			}
			go s.runTurn(text)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		case "/api/confirm":
			var body struct {
				ConfirmID string `json:"confirm_id"`
				Answer    string `json:"answer"`
				Note      string `json:"note"`
			}
			if err := readJSONBody(r, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON"})
				return
			}
			if body.Answer != "y" && body.Answer != "n" && body.Answer != "a" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "answer 只能是 y / n / a"})
				return
			}
			s.confirmMu.Lock()
			ch, ok := s.pending[body.ConfirmID]
			s.confirmMu.Unlock()
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "这次确认已经失效"})
				return
			}
			select {
			case ch <- confirmReply{answer: body.Answer, note: strings.TrimSpace(body.Note)}:
			default:
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		case "/api/cancel":
			cancelled := s.cancelActiveRun()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": cancelled})
		case "/api/sessions":
			if !s.tryStartBusy() {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "Agent 正在运行中"})
				return
			}
			defer s.endBusy()
			id := "web-" + randomConfirmID()
			s.switchSession(id)
			_ = s.session.Save()
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":         true,
				"session_id": id,
				"sessions":   s.listSessions(),
			})
		case "/api/sessions/select":
			var body struct {
				ID string `json:"id"`
			}
			if err := readJSONBody(r, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON"})
				return
			}
			id := strings.TrimSpace(body.ID)
			if !memory.ValidSessionID(id) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的会话 ID"})
				return
			}
			if !s.tryStartBusy() {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "Agent 正在运行中"})
				return
			}
			defer s.endBusy()
			s.switchSession(id)
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":         true,
				"session_id": id,
				"sessions":   s.listSessions(),
			})
		case "/api/sessions/delete":
			var body struct {
				ID string `json:"id"`
			}
			if err := readJSONBody(r, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON"})
				return
			}
			id := strings.TrimSpace(body.ID)
			if !memory.ValidSessionID(id) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的会话 ID"})
				return
			}
			if !s.tryStartBusy() {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "Agent 正在运行中"})
				return
			}
			defer s.endBusy()
			_ = memory.RemoveSession(s.eng.Config.StateDir, id)
			if id == s.sessionID {
				remaining, _ := memory.ListSessions(s.eng.Config.StateDir)
				nextID := "web"
				if len(remaining) > 0 {
					nextID = remaining[0].ID
				}
				s.switchSession(nextID)
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":         true,
				"session_id": s.sessionID,
				"sessions":   s.listSessions(),
			})
		case "/api/reset":
			if !s.tryStartBusy() {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "Agent 正在运行中"})
				return
			}
			defer s.endBusy()

			sess := s.newSession(s.sessionID)
			if len(sess.Messages) > 1 {
				sess.Messages = sess.Messages[:1]
			}
			_ = sess.Save()
			s.snapMu.Lock()
			s.restoredMessages = nil
			s.snapMu.Unlock()
			s.updateSnapshot(sess.Messages, 0, nil, sess.Perms.Mode())

			s.evMu.Lock()
			s.history = nil
			s.evMu.Unlock()

			snap := s.snapshot()
			s.emit("reset", map[string]any{
				"messages":      snap.Messages,
				"prompt_tokens": snap.PromptTokens,
				"plan":          snap.Plan,
				"mode":          snap.Mode,
				"sessions":      s.listSessions(),
				"session_id":    s.sessionID,
			})
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		}
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, ev map[string]any) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ch := make(chan map[string]any, 128)
	s.evMu.Lock()
	backlog := append([]map[string]any(nil), s.history...)
	s.subscribers[ch] = struct{}{}
	s.evMu.Unlock()

	defer func() {
		s.evMu.Lock()
		delete(s.subscribers, ch)
		s.evMu.Unlock()
	}()

	for _, ev := range backlog {
		if err := writeSSEEvent(w, flusher, ev); err != nil {
			return
		}
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			if err := writeSSEEvent(w, flusher, ev); err != nil {
				return
			}
		case <-ticker.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
