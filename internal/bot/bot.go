// 常驻聊天机器人：用户白名单、聊天确认、出错整轮回滚、定时任务与心跳触发。
package bot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"nanoagent/internal/channel"
	"nanoagent/internal/engine"
	"nanoagent/internal/llm"
	"nanoagent/internal/memory"
	"nanoagent/internal/policy"
	"nanoagent/internal/scheduler"
)

// DefaultConfirmWait 是聊天确认默认超时时间，超时视为拒绝。
const DefaultConfirmWait = 120 * time.Second

// Bot 将 Engine 与 Channel、Scheduler 串联起来。
type Bot struct {
	Engine        *engine.Engine
	Allowed       map[string]bool
	ConfirmWait   time.Duration
	SessionPrefix string
}

// New 创建带默认确认超时时间的 Bot。
func New(eng *engine.Engine, allowed map[string]bool) *Bot {
	return &Bot{
		Engine:        eng,
		Allowed:       allowed,
		ConfirmWait:   DefaultConfirmWait,
		SessionPrefix: "bot",
	}
}

func sanitizeSessionID(id string) string {
	var b strings.Builder
	b.Grow(len(id))
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

func (b *Bot) sessionName(chatID string) string {
	prefix := strings.TrimSpace(b.SessionPrefix)
	if prefix == "" {
		prefix = "bot"
	}
	return fmt.Sprintf("%s-%s", prefix, sanitizeSessionID(chatID))
}

// MakeChatAsk 返回通过聊天渠道向用户发起权限确认的 policy.AskFunc。
// 若渠道实现了 channel.ConfirmChannel（如飞书互动卡片），优先发起卡片按钮审批，失败时自动回落纯文本确认。
func MakeChatAsk(ctx context.Context, ch channel.Channel, chatID, userID string, wait time.Duration) policy.AskFunc {
	if wait <= 0 {
		wait = DefaultConfirmWait
	}
	return func(name string, args map[string]any) (string, string) {
		rendered := policy.RenderCall(name, args, 400)
		if cc, ok := ch.(channel.ConfirmChannel); ok {
			res, err := cc.RequestConfirm(ctx, channel.ConfirmRequest{
				ChatID:       chatID,
				UserID:       userID,
				ToolName:     name,
				Rendered:     rendered,
				Rememberable: policy.Rememberable[name],
				Timeout:      wait,
			})
			if err == nil {
				return res.Answer, res.Note
			}
			// 发卡片失败时回落纯文本 y/n/a 审批
		}
		opts := "y 允许 / n 拒绝（可附原因，如：n 先列出来给我看）"
		if policy.Rememberable[name] {
			opts += " / a 本会话一直允许"
		}
		prompt := fmt.Sprintf("[确认请求] 工具：%s\n%s\n\n请回复：%s\n（%d 秒内未回复视为拒绝）",
			name, rendered, opts, int(wait.Seconds()))
		_ = ch.Send(ctx, chatID, prompt)

		deadline := time.Now().Add(wait)
		for time.Now().Before(deadline) {
			left := time.Until(deadline)
			if left <= 0 {
				break
			}
			timeout := 20 * time.Second
			if left < timeout {
				timeout = left
			}
			msgs, err := ch.Fetch(ctx, timeout)
			if err != nil {
				if ctx.Err() != nil {
					return "n", "确认超时"
				}
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if len(msgs) == 0 {
				sleep := 20 * time.Millisecond
				if rem := time.Until(deadline); rem < sleep {
					sleep = rem
				}
				if sleep > 0 {
					select {
					case <-ctx.Done():
						return "n", "确认超时"
					case <-time.After(sleep):
					}
				}
				continue
			}
			for i, m := range msgs {
				ans, note, _ := strings.Cut(strings.TrimSpace(m.Text), " ")
				lower := strings.ToLower(ans)
				if m.ChatID == chatID && (lower == "y" || lower == "n" || lower == "a") {
					for _, rest := range msgs[i+1:] {
						ch.PushPending(rest)
					}
					return lower, strings.TrimSpace(note)
				}
				ch.PushPending(m)
			}
		}
		return "n", "确认超时"
	}
}

// HandleMessage 处理一条入站消息：校验白名单 -> 处理内置指令 -> 运行 Engine（失败整轮回滚）-> 保存并回复。
func (b *Bot) HandleMessage(ctx context.Context, ch channel.Channel, client llm.Client, sessions map[string]*engine.Session, msg channel.Message) {
	if !b.Allowed[msg.UserID] {
		b.Engine.Config.Log(fmt.Sprintf("[忽略] 非白名单用户 %s（如需放行，请加入白名单配置）", msg.UserID))
		return
	}

	sessName := b.sessionName(msg.ChatID)
	cmd := strings.TrimSpace(msg.Text)
	if cmd == "/reset" {
		delete(sessions, msg.ChatID)
		_ = memory.RemoveSession(b.Engine.Config.StateDir, sessName)
		_ = ch.Send(ctx, msg.ChatID, "会话已重置。")
		return
	}
	if cmd == "/tasks" {
		var mine []scheduler.Task
		for _, t := range b.Engine.Scheduler.Tasks() {
			if t.ChatID == msg.ChatID {
				mine = append(mine, t)
			}
		}
		_ = ch.Send(ctx, msg.ChatID, scheduler.FormatTasks(mine))
		return
	}

	s := sessions[msg.ChatID]
	if s == nil {
		s = b.Engine.NewSession(sessName, engine.SessionOptions{
			Ask:     MakeChatAsk(ctx, ch, msg.ChatID, msg.UserID, b.ConfirmWait),
			Persist: true,
		})
		sessions[msg.ChatID] = s
	}

	text := msg.Text
	if strings.HasPrefix(cmd, "/plan ") {
		text = engine.EnterPlanMode(s, strings.TrimPrefix(cmd, "/plan "))
	}

	backup := memory.CloneMessages(s.Messages)
	reply, err := b.Engine.Run(ctx, s, text, client, engine.WithChatID(msg.ChatID))
	if err != nil {
		s.Messages = backup
		reply = fmt.Sprintf("[出错，本轮已撤销] %s", err.Error())
	}

	_ = s.Save()
	_ = ch.Send(ctx, msg.ChatID, reply)
}

// RunDueTasks 执行所有已到期的定时任务与心跳巡检。
func (b *Bot) RunDueTasks(ctx context.Context, ch channel.Channel, client llm.Client) {
	sched := b.Engine.Scheduler
	for _, task := range sched.Due() {
		sched.MarkStarted(task)
		s := b.Engine.NewSession("task-"+task.ID, engine.SessionOptions{
			Ask:     scheduler.MakeTaskAsk(task),
			Persist: false,
		})
		reply, err := b.Engine.Run(ctx, s, scheduler.TaskInput(task), client, engine.WithChatID(task.ChatID))
		if err != nil {
			reply = fmt.Sprintf("[定时任务出错] %s", err.Error())
		}
		if task.Kind == "heartbeat" && strings.TrimSpace(reply) == scheduler.HeartbeatOK {
			b.Engine.Config.Log(fmt.Sprintf("[心跳] %s 无异常", task.ID))
			continue
		}
		_ = ch.Send(ctx, task.ChatID, fmt.Sprintf("[任务 %s]\n%s", task.ID, reply))
	}
}
