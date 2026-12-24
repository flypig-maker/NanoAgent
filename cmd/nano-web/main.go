// NanoAgent 本地 Web 可视化调试端入口。
//
// 用法：
//
//	go run ./cmd/nano-web -demo   # 演示模式：自动隔离临时目录，无需 API Key
//	go run ./cmd/nano-web         # 真实模式：读取 API_KEY / BASE_URL / MODEL / NANO_WORKSPACE
package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"nanoagent/internal/engine"
	"nanoagent/internal/llm"
	"nanoagent/internal/web"

	"github.com/joho/godotenv"
)

func defaultPort() int {
	if raw := os.Getenv("PORT"); raw != "" {
		if p, err := strconv.Atoi(raw); err == nil && p > 0 {
			return p
		}
	}
	return 8765
}

func main() {
	// 1. 解析命令行标志（默认只监听本地回环地址 127.0.0.1，避免暴露到局域网）。
	demo := flag.Bool("demo", false, "演示模式：使用脚本化的假模型，不需要 API Key")
	port := flag.Int("port", defaultPort(), "监听端口")
	host := flag.String("host", "127.0.0.1", "监听地址")
	flag.Parse()
	_ = godotenv.Load()

	cfg := engine.DefaultConfigFromEnv()
	baseURL := os.Getenv("BASE_URL")
	if baseURL == "" {
		baseURL = llm.DefaultBaseURL
	}

	// 2. 根据模式选择客户端与目录隔离策略。
	var client llm.Client
	if *demo {
		// 演示模式把工作区与状态目录都放到系统临时目录，避免污染用户真实文件。
		ws, err := os.MkdirTemp("", "nano-demo-ws-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "创建临时演示工作区失败：%v\n", err)
			os.Exit(1)
		}
		state, err := os.MkdirTemp("", "nano-demo-state-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "创建临时演示状态目录失败：%v\n", err)
			os.Exit(1)
		}
		cfg.Workspace = ws
		cfg.StateDir = state
		client = web.NewDemoClient(800 * time.Millisecond)
	} else {
		apiKey := os.Getenv("API_KEY")
		if apiKey == "" {
			fmt.Fprintln(os.Stderr, "缺少 API_KEY。先 export API_KEY=你的模型密钥，或者用 -demo 先看看效果。")
			os.Exit(1)
		}
		client = llm.NewOpenAIClient(apiKey, baseURL)
	}

	// 3. 初始化核心引擎；仅真实模式加载用户配置的 MCP 服务器。
	eng := engine.New(cfg)
	defer eng.Close()
	if !*demo {
		eng.LoadMCPServers("", cfg.Log)
	}

	// 4. 构造内嵌前端的 HTTP 服务并启动监听。
	srv := web.NewServer(eng, client, web.Options{
		Demo:    *demo,
		BaseURL: baseURL,
	})

	addr := net.JoinHostPort(*host, strconv.Itoa(*port))
	modelLabel := eng.Config.Model
	if *demo {
		modelLabel = "demo（脚本化模拟模型）"
	}
	fmt.Printf("NanoAgent Console：http://%s\n", addr)
	fmt.Printf("  模型：%s\n", modelLabel)
	fmt.Printf("  工作区：%s\n", eng.Config.Workspace)

	if err := http.ListenAndServe(addr, srv); err != nil {
		fmt.Fprintf(os.Stderr, "服务启动失败：%v\n", err)
		os.Exit(1)
	}
}
