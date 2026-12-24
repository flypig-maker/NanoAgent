// 飞书 WebSocket 长连接消息渠道实现（无需公网 IP、域名或 Webhook）。
package feishu

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"nanoagent/internal/channel"
)

const (
	// MaxLen 是单条飞书文本消息的分段字符上限（按 rune 计）。
	MaxLen             = 3500
	dedupTTL           = 10 * time.Minute
	defaultConfirmWait = 120 * time.Second
)

var _ channel.ConfirmChannel = (*Client)(nil)

type pendingConfirm struct {
	id       string
	chatID   string
	userID   string
	toolName string
	rendered string
	ch       chan channel.ConfirmResult
}

// Client 通过飞书官方 SDK 的 WebSocket 长连接收发私聊文本消息与互动卡片审批，实现 channel.ConfirmChannel。
type Client struct {
	appID     string
	appSecret string
	client    *lark.Client
	wsClient  *larkws.Client
	inbox     chan channel.Message
	log       func(string)
	// sendFn / sendCardFn 供单元测试替换真实 HTTP 发消息调用。
	sendFn     func(ctx context.Context, chatID, contentJSON string) error
	sendCardFn func(ctx context.Context, chatID, cardJSON string) error

	mu       sync.Mutex
	pending  []channel.Message
	seen     map[string]time.Time       // message_id -> 首次接收时间，用于拦截重试推送
	confirms map[string]*pendingConfirm // confirm_id -> 等待按钮回调的审批项
}

// New 创建飞书长连接渠道实例（构造阶段不会发起网络连接，需调用 Start 启动）。
func New(appID, appSecret string, log func(string)) *Client {
	if log == nil {
		log = func(string) {}
	}
	c := &Client{
		appID:     appID,
		appSecret: appSecret,
		client:    lark.NewClient(appID, appSecret),
		inbox:     make(chan channel.Message, 128),
		log:       log,
		seen:      make(map[string]time.Time),
		confirms:  make(map[string]*pendingConfirm),
	}
	handler := dispatcher.NewEventDispatcher("", "").
		OnP2MessageReceiveV1(c.handleEvent).
		OnP2CardActionTrigger(c.handleCardAction)
	c.wsClient = larkws.NewClient(appID, appSecret,
		larkws.WithEventHandler(handler),
		larkws.WithAutoReconnect(true),
		larkws.WithLogLevel(larkcore.LogLevelWarn),
	)
	return c
}

// Start 阻塞启动飞书 WebSocket 长连接，建议在独立 goroutine 中调用。
func (c *Client) Start(ctx context.Context) error {
	return c.wsClient.Start(ctx)
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// markSeen 记录消息 ID 并清理过期项；若在 TTL 内已处理过则返回 false。
func (c *Client) markSeen(msgID string, now time.Time) bool {
	if msgID == "" {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, ts := range c.seen {
		if now.Sub(ts) > dedupTTL {
			delete(c.seen, id)
		}
	}
	if _, exists := c.seen[msgID]; exists {
		return false
	}
	c.seen[msgID] = now
	return true
}

// handleEvent 处理飞书 im.message.receive_v1 事件，必须快速返回以避免触发 3 秒重试。
func (c *Client) handleEvent(ctx context.Context, event *larkim.P2MessageReceiveV1) error {
	if event == nil || event.Event == nil || event.Event.Message == nil {
		return nil
	}
	sender := event.Event.Sender
	if sender != nil && sender.SenderType != nil && *sender.SenderType != "user" {
		return nil
	}
	msg := event.Event.Message
	if derefStr(msg.ChatType) != "p2p" {
		c.log(fmt.Sprintf("[feishu] 忽略非私聊消息（chat_type=%s）", derefStr(msg.ChatType)))
		return nil
	}
	if derefStr(msg.MessageType) != "text" {
		return nil
	}
	if !c.markSeen(derefStr(msg.MessageId), time.Now()) {
		return nil
	}

	var body struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(derefStr(msg.Content)), &body); err != nil {
		c.log(fmt.Sprintf("[feishu] 解析消息内容失败：%v", err))
		return nil
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		return nil
	}

	chatID := derefStr(msg.ChatId)
	userID := ""
	if sender != nil && sender.SenderId != nil {
		userID = derefStr(sender.SenderId.OpenId)
	}
	if chatID == "" {
		return nil
	}

	incoming := channel.Message{
		ChatID: chatID,
		UserID: userID,
		Text:   text,
	}
	select {
	case c.inbox <- incoming:
	default:
		c.log(fmt.Sprintf("[feishu] 接收队列已满，丢弃消息 %s", derefStr(msg.MessageId)))
	}
	return nil
}

// Fetch 在 timeout 内等待至少一条入站消息，并将队列中当前已到达的消息一并取出。
func (c *Client) Fetch(ctx context.Context, timeout time.Duration) ([]channel.Message, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var first channel.Message
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case first = <-c.inbox:
	case <-timer.C:
		return nil, nil
	}

	out := []channel.Message{first}
	for {
		select {
		case m := <-c.inbox:
			out = append(out, m)
		default:
			return out, nil
		}
	}
}

// Poll 优先交出等待确认期间暂存的消息，没有积压时再等待 inbox。
func (c *Client) Poll(ctx context.Context, timeout time.Duration) ([]channel.Message, error) {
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

// PushPending 将确认期间收到的无关消息放回积压队列，避免消息丢失。
func (c *Client) PushPending(msg channel.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = append(c.pending, msg)
}

// Send 按 MaxLen 字符（rune）分段发送文本消息，每段严格经 json.Marshal 编码。
func (c *Client) Send(ctx context.Context, chatID, text string) error {
	if text == "" {
		text = "（空回复）"
	}
	runes := []rune(text)
	for i := 0; i < len(runes); i += MaxLen {
		end := i + MaxLen
		if end > len(runes) {
			end = len(runes)
		}
		payload, err := json.Marshal(map[string]string{"text": string(runes[i:end])})
		if err != nil {
			return err
		}
		contentJSON := string(payload)
		if c.sendFn != nil {
			if err := c.sendFn(ctx, chatID, contentJSON); err != nil {
				return err
			}
			continue
		}
		req := larkim.NewCreateMessageReqBuilder().
			ReceiveIdType("chat_id").
			Body(larkim.NewCreateMessageReqBodyBuilder().
				MsgType("text").
				ReceiveId(chatID).
				Content(contentJSON).
				Build()).
			Build()
		resp, err := c.client.Im.Message.Create(ctx, req)
		if err != nil {
			return err
		}
		if !resp.Success() {
			return fmt.Errorf("飞书发送消息失败: code=%d msg=%s log_id=%s", resp.Code, resp.Msg, resp.RequestId())
		}
	}
	return nil
}

func randomConfirmID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%012x", time.Now().UnixNano()&0xffffffffffff)
}

func safeCardCode(s string) string {
	return strings.ReplaceAll(s, "```", "'''")
}

func buildConfirmCard(req channel.ConfirmRequest) map[string]any {
	actions := []map[string]any{
		{
			"tag":  "button",
			"text": map[string]any{"tag": "plain_text", "content": "允许执行"},
			"type": "primary",
			"value": map[string]any{
				"confirm_id": req.ID,
				"answer":     "y",
			},
		},
	}
	if req.Rememberable {
		actions = append(actions, map[string]any{
			"tag":  "button",
			"text": map[string]any{"tag": "plain_text", "content": "本会话一直允许"},
			"type": "default",
			"value": map[string]any{
				"confirm_id": req.ID,
				"answer":     "a",
			},
		})
	}
	actions = append(actions, map[string]any{
		"tag":  "button",
		"text": map[string]any{"tag": "plain_text", "content": "拒绝"},
		"type": "danger",
		"value": map[string]any{
			"confirm_id": req.ID,
			"answer":     "n",
		},
	})

	md := fmt.Sprintf("```text\n%s\n```", safeCardCode(req.Rendered))
	note := fmt.Sprintf("也可直接回复 y / n 原因 / a（%d 秒内未操作视为拒绝）", int(req.Timeout.Seconds()))
	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": "orange",
			"title":    map[string]any{"tag": "plain_text", "content": "权限确认 · " + req.ToolName},
		},
		"elements": []map[string]any{
			{"tag": "markdown", "content": md},
			{"tag": "action", "actions": actions},
			{
				"tag":      "note",
				"elements": []map[string]any{{"tag": "plain_text", "content": note}},
			},
		},
	}
}

func buildResolvedCard(toolName, rendered, answer string) map[string]any {
	template := "green"
	title := "已允许 · " + toolName
	statusText := "审批结果：已允许执行"
	if answer == "a" {
		title = "已允许（本会话一直允许）· " + toolName
		statusText = "审批结果：本会话一直允许该工具"
	} else if answer == "n" {
		template = "red"
		title = "已拒绝 · " + toolName
		statusText = "审批结果：已拒绝执行"
	}
	md := fmt.Sprintf("```text\n%s\n```", safeCardCode(rendered))
	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": template,
			"title":    map[string]any{"tag": "plain_text", "content": title},
		},
		"elements": []map[string]any{
			{"tag": "markdown", "content": md},
			{
				"tag":      "note",
				"elements": []map[string]any{{"tag": "plain_text", "content": statusText}},
			},
		},
	}
}

// handleCardAction 处理飞书互动卡片按钮点击回调，校验操作人后唤醒等待中的 RequestConfirm 并原地刷新卡片。
func (c *Client) handleCardAction(ctx context.Context, event *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	if event == nil || event.Event == nil || event.Event.Action == nil {
		return &callback.CardActionTriggerResponse{}, nil
	}
	val := event.Event.Action.Value
	confirmID, _ := val["confirm_id"].(string)
	answer, _ := val["answer"].(string)
	answer = strings.ToLower(strings.TrimSpace(answer))
	if confirmID == "" || (answer != "y" && answer != "n" && answer != "a") {
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "warning", Content: "无效的审批参数"},
		}, nil
	}

	opOpenID := ""
	if event.Event.Operator != nil {
		opOpenID = event.Event.Operator.OpenID
	}

	c.mu.Lock()
	entry, ok := c.confirms[confirmID]
	if !ok {
		c.mu.Unlock()
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "info", Content: "该审批已处理或已超时"},
		}, nil
	}
	if entry.userID != "" && opOpenID != "" && opOpenID != entry.userID {
		c.mu.Unlock()
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "warning", Content: "仅允许发起人本人审批"},
		}, nil
	}
	delete(c.confirms, confirmID)
	c.mu.Unlock()

	select {
	case entry.ch <- channel.ConfirmResult{Answer: answer}:
	default:
	}

	toastType := "success"
	toastText := "已允许执行"
	if answer == "a" {
		toastText = "已允许（本会话一直允许）"
	} else if answer == "n" {
		toastType = "info"
		toastText = "已拒绝执行"
	}
	return &callback.CardActionTriggerResponse{
		Toast: &callback.Toast{Type: toastType, Content: toastText},
		Card: &callback.Card{
			Type: "raw",
			Data: buildResolvedCard(entry.toolName, entry.rendered, answer),
		},
	}, nil
}

// RequestConfirm 发送飞书互动审批卡片，同时监听按钮点击回调与文字 y/n/a 回复（兼容未开启回调的环境）。
func (c *Client) RequestConfirm(ctx context.Context, req channel.ConfirmRequest) (channel.ConfirmResult, error) {
	if req.ID == "" {
		req.ID = randomConfirmID()
	}
	if req.Timeout <= 0 {
		req.Timeout = defaultConfirmWait
	}

	cardBytes, err := json.Marshal(buildConfirmCard(req))
	if err != nil {
		return channel.ConfirmResult{}, err
	}
	cardJSON := string(cardBytes)

	entry := &pendingConfirm{
		id:       req.ID,
		chatID:   req.ChatID,
		userID:   req.UserID,
		toolName: req.ToolName,
		rendered: req.Rendered,
		ch:       make(chan channel.ConfirmResult, 1),
	}
	c.mu.Lock()
	c.confirms[req.ID] = entry
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.confirms, req.ID)
		c.mu.Unlock()
	}()

	if c.sendCardFn != nil {
		if err := c.sendCardFn(ctx, req.ChatID, cardJSON); err != nil {
			return channel.ConfirmResult{}, err
		}
	} else {
		imReq := larkim.NewCreateMessageReqBuilder().
			ReceiveIdType("chat_id").
			Body(larkim.NewCreateMessageReqBodyBuilder().
				MsgType("interactive").
				ReceiveId(req.ChatID).
				Content(cardJSON).
				Build()).
			Build()
		resp, err := c.client.Im.Message.Create(ctx, imReq)
		if err != nil {
			return channel.ConfirmResult{}, err
		}
		if !resp.Success() {
			return channel.ConfirmResult{}, fmt.Errorf("飞书发送审批卡片失败: code=%d msg=%s log_id=%s", resp.Code, resp.Msg, resp.RequestId())
		}
	}

	timer := time.NewTimer(req.Timeout)
	defer timer.Stop()
	for {
		select {
		case res := <-entry.ch:
			return res, nil
		case msg := <-c.inbox:
			ans, note, _ := strings.Cut(strings.TrimSpace(msg.Text), " ")
			lower := strings.ToLower(ans)
			if msg.ChatID == req.ChatID && (lower == "y" || lower == "n" || lower == "a") {
				return channel.ConfirmResult{Answer: lower, Note: strings.TrimSpace(note)}, nil
			}
			c.PushPending(msg)
		case <-ctx.Done():
			return channel.ConfirmResult{Answer: "n", Note: "确认超时"}, nil
		case <-timer.C:
			return channel.ConfirmResult{Answer: "n", Note: "确认超时"}, nil
		}
	}
}
