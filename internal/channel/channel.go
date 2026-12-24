// 通用消息渠道抽象，解耦传输协议（飞书等）与 Bot 业务逻辑。
package channel

import (
	"context"
	"time"
)

// Message 表示从聊天渠道收到的一条私聊文本消息。
type Message struct {
	ChatID string
	UserID string
	Text   string
}

// Channel 定义聊天渠道传输层接口。
type Channel interface {
	Fetch(ctx context.Context, timeout time.Duration) ([]Message, error)
	Poll(ctx context.Context, timeout time.Duration) ([]Message, error)
	Send(ctx context.Context, chatID, text string) error
	PushPending(msg Message)
}

// ConfirmRequest 描述一次需要用户审批的工具执行请求。
type ConfirmRequest struct {
	ID           string
	ChatID       string
	UserID       string
	ToolName     string
	Rendered     string
	Rememberable bool
	Timeout      time.Duration
}

// ConfirmResult 表示用户对审批请求的决定。
type ConfirmResult struct {
	Answer string // "y" / "n" / "a"
	Note   string
}

// ConfirmChannel 是可选的互动审批接口（如飞书互动卡片按钮审批）。
type ConfirmChannel interface {
	Channel
	RequestConfirm(ctx context.Context, req ConfirmRequest) (ConfirmResult, error)
}
