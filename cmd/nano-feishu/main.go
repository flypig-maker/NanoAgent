// NanoAgent 常驻飞书 Bot 入口（基于官方 SDK WebSocket 长连接，无需公网 IP 或 Webhook）：
// 接收私聊文本消息 + open_id 白名单校验 + 聊天确认 + 每轮顺便检查并执行到期的定时任务与心跳。
//
// 必需环境变量：FEISHU_APP_ID、FEISHU_APP_SECRET、API_KEY
// 推荐环境变量：FEISHU_ALLOWED_USERS（逗号分隔的飞书 open_id，例如 ou_xxx）
// 可选环境变量：BASE_URL、MODEL、NANO_WORKSPACE、NANO_STATE_DIR
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"nanoagent/internal/bot"
	"nanoagent/internal/channel/feishu"
	"nanoagent/internal/engine"
	"nanoagent/internal/llm"
)

// 缩短等待间隔，给 RunDueTasks 留出定时检查机会。
const feishuPollTimeout = 10 * time.Second

func parseFeishuAllowedUsers(raw string) map[string]bool {
	allowed := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			allowed[part] = true
		}
	}
	return allowed
}

func main() {
	// 1. 尝试加载当前目录 .env（不存在时忽略），再校验必需环境变量。
	_ = godotenv.Load()
	appID := strings.TrimSpace(os.Getenv("FEISHU_APP_ID"))
	if appID == "" {
		fmt.Fprintln(os.Stderr, "必须设置 FEISHU_APP_ID")
		os.Exit(1)
	}
	appSecret := strings.TrimSpace(os.Getenv("FEISHU_APP_SECRET"))
	if appSecret == "" {
		fmt.Fprintln(os.Stderr, "必须设置 FEISHU_APP_SECRET")
		os.Exit(1)
	}
	apiKey := strings.TrimSpace(os.Getenv("API_KEY"))
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "必须设置 API_KEY")
		os.Exit(1)
	}

	// 2. 白名单为空时保持“默认全部拒绝”，但仍允许启动以便用户先私聊获取自己的 open_id。
	allowed := parseFeishuAllowedUsers(os.Getenv("FEISHU_ALLOWED_USERS"))
	if len(allowed) == 0 {
		fmt.Println("[提示] 未配置 FEISHU_ALLOWED_USERS，当前默认拒绝所有消息。")
		fmt.Println("[提示] 请先在飞书给机器人发一条私聊消息，从日志里复制你的 open_id，填入 .env 的 FEISHU_ALLOWED_USERS 后重启。")
	}

	// 3. 初始化模型客户端、核心引擎并接入 MCP 服务器。
	cfg := engine.DefaultConfigFromEnv()
	client := llm.NewOpenAIClient(apiKey, os.Getenv("BASE_URL"))
	eng := engine.New(cfg)
	defer eng.Close()
	eng.LoadMCPServers("", cfg.Log)

	// 4. 初始化飞书长连接渠道与 Bot，并监听 SIGINT/SIGTERM 优雅退出。
	fs := feishu.New(appID, appSecret, cfg.Log)
	b := bot.New(eng, allowed)
	b.SessionPrefix = "feishu"
	sessions := make(map[string]*engine.Session)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	wsErrCh := make(chan error, 1)
	go func() {
		wsErrCh <- fs.Start(ctx)
	}()

	fmt.Printf("NanoAgent (飞书长连接 Bot) 已启动 | 工作区: %s | 模型: %s\n", eng.Config.Workspace, eng.Config.Model)

	// 5. 常驻事件循环：收消息处理 -> 检查到期定时任务与心跳。
	for {
		select {
		case err := <-wsErrCh:
			if ctx.Err() == nil && err != nil {
				fmt.Fprintf(os.Stderr, "[飞书长连接异常退出] %v\n", err)
				os.Exit(1)
			}
			return
		default:
		}

		batch, err := fs.Poll(ctx, feishuPollTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			fmt.Printf("[飞书轮询出错] %v，2 秒后重试\n", err)
			time.Sleep(2 * time.Second)
			continue
		}
		for _, msg := range batch {
			b.HandleMessage(ctx, fs, client, sessions, msg)
		}
		b.RunDueTasks(ctx, fs, client)
	}
}
