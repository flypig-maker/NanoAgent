// NanoAgent 命令行交互入口（REPL）：支持 /plan 只读计划模式、会话持久化与 MCP 加载。
//
// 必需环境变量：API_KEY
// 可选环境变量：BASE_URL、MODEL、NANO_WORKSPACE、NANO_STATE_DIR
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"nanoagent/internal/engine"
	"nanoagent/internal/llm"

	"github.com/joho/godotenv"
)

func main() {
	// 1. 读取密钥和运行时配置。
	_ = godotenv.Load()
	apiKey := os.Getenv("API_KEY")
	baseURL := os.Getenv("BASE_URL")
	cfg := engine.DefaultConfigFromEnv()

	// 2. 初始化模型客户端与核心引擎；退出时优雅关闭全部 MCP 子进程。
	client := llm.NewOpenAIClient(apiKey, baseURL)
	eng := engine.New(cfg)
	defer eng.Close()

	// 3. 先启动并注册 MCP 工具，再创建会话，确保 system/tools 清单完整。
	eng.LoadMCPServers("", cfg.Log)
	session := eng.NewSession("default", engine.SessionOptions{Persist: true})

	// 4. 扩大 Scanner 缓冲至 4MB，支持在终端粘贴较长代码或报错日志。
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	ctx := context.Background()

	fmt.Printf("NanoAgent (Go) 已启动 | 工作区: %s | 模型: %s\n", eng.Config.Workspace, eng.Config.Model)
	fmt.Println("输入 /plan <任务> 进入只读计划模式，输入 exit/quit 退出。")

	// 5. REPL 主循环：读输入 -> 识别退出/计划指令 -> 跑一轮 Agent -> 打印并存盘。
	for {
		fmt.Print("你> ")
		if !scanner.Scan() {
			break
		}
		q := strings.TrimSpace(scanner.Text())
		if q == "" {
			continue
		}
		if q == "exit" || q == "quit" {
			break
		}
		if strings.HasPrefix(q, "/plan ") {
			q = engine.EnterPlanMode(session, strings.TrimPrefix(q, "/plan "))
		}
		var (
			inReasoning  bool
			stepStreamed bool
		)
		eng.OnToolStart = func(ctx context.Context, call llm.ToolCall) {
			if inReasoning || stepStreamed {
				fmt.Println()
			}
			inReasoning = false
			stepStreamed = false
		}
		reply, err := eng.Run(ctx, session, q, client, engine.WithDelta(func(d llm.StreamDelta) {
			if d.ReasoningContent != "" {
				if !inReasoning {
					fmt.Print("\n[思考] ")
					inReasoning = true
				}
				fmt.Print(d.ReasoningContent)
			}
			if d.Content != "" {
				if inReasoning {
					fmt.Print("\n")
					inReasoning = false
				}
				if !stepStreamed {
					fmt.Print("\n")
					stepStreamed = true
				}
				fmt.Print(d.Content)
			}
		}))
		eng.OnToolStart = nil
		if err != nil {
			fmt.Fprintf(os.Stderr, "\n[出错] %v\n\n", err)
			continue
		}
		if stepStreamed {
			fmt.Print("\n\n")
		} else {
			fmt.Printf("\n%s\n\n", reply)
		}
		// 每轮对话结束立刻落盘，防止异常退出丢失历史。
		if err := session.Save(); err != nil {
			fmt.Fprintf(os.Stderr, "[保存会话失败] %v\n", err)
		}
	}
}
