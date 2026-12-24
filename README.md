# NanoAgent

使用 **Go 1.26+** 构建的轻量级 AI Agent 运行时与开发者控制台，零 Agent 框架、零 Web 框架。直接依赖仅包括：

- `github.com/openai/openai-go/v4`（OpenAI 兼容 Chat Completions 客户端）
- `github.com/larksuite/oapi-sdk-go/v3`（飞书 WebSocket 长连接 Bot）
- `github.com/joho/godotenv`（自动加载 `.env` 环境变量）

提供三种运行方式：**CLI 终端**、**Web Execution Console（Langfuse 风格 Trace 树与执行流程图）**、**飞书长连接 Bot（含定时任务与心跳巡检）**。

## 界面预览

### Web Execution Console（深色主题 · 并行执行流程图与多会话）

![NanoAgent Web Execution Console](docs/assets/console-flow.png)

### 飞书长连接 Bot（互动卡片审批与原地状态刷新）

![NanoAgent 飞书互动卡片审批](docs/assets/feishu-card.png)

## 架构分层

```text
Layer 4 (入口)     cmd/nano (CLI)   |   cmd/nano-web (Console)   |   cmd/nano-feishu (飞书 Bot)
                                                   │
Layer 3 (适配器)                      internal/web       internal/bot
                                                   │
Layer 2 (编排引擎)                          internal/engine (loop / session / plan / subagent)
                                                   │
Layer 1 (能力子包)   tool (+mcp)  |  policy  |  memory  |  skill  |  scheduler  |  channel/feishu
                                                   │
Layer 0 (基础抽象)            internal/llm  |  internal/fsutil  |  internal/channel
```

## 核心模块

| 包路径 | 职责 |
| :--- | :--- |
| `internal/llm` | 基于 `openai-go/v4` 的 Chat Completions 防腐层，支持 `ChatStream` 流式增量输出，透传 `reasoning_content` 与 token 用量 |
| `internal/fsutil` | 工作区边界校验、软链接展开、原子文件写入、rune 安全截断与参数提取 |
| `internal/channel` | 通用消息渠道抽象（`Message`、`Channel` 与可选互动审批 `ConfirmChannel` 接口） |
| `internal/channel/feishu` | 飞书 WebSocket 长连接实现（私聊过滤、`message_id` 去重、互动卡片按钮审批与原地刷新、JSON 安全分段发送） |
| `internal/policy` | 三关权限策略引擎：硬规则（路径越界 / `skills/` 只读 / 高危命令拦截）→ 风险分级与计划模式 → 人工确认 |
| `internal/tool` | 并发安全工具注册表、8 个内置工具（`list_dir` / `read_file` 行号分页 / `edit_file` 局部原子替换 / `write_file` / `grep_search` / `find_files` / `run_shell` 进程组强杀 / `fetch_url`）与手写 stdio + Streamable HTTP（JSON/SSE）MCP 客户端 |
| `internal/memory` | 上下文三层瘦身（头尾截断 → 原地折叠旧工具输出 → 摘要压缩）、会话 JSON 持久化与多会话列举/校验、`MEMORY.md` 长期记忆与历史检索 |
| `internal/skill` | `AGENTS.md` 工作区说明常驻注入、`skills/*/SKILL.md` 索引与按需加载（带 `[skill]` 免折叠标记） |
| `internal/scheduler` | 定时任务（`every` / `daily`、最小 5 分钟、不补跑、禁止预授权 `run_shell`）与静默心跳巡检 |
| `internal/engine` | `Engine`、`Session`、主循环 `loop`、全链路 Cancel（保持 `tool_call_id` 配对）、死循环检测与熔断、MCP 按需加载（`load_mcp_tools`）、代码级强制只读 `/plan` 模式、隔离与并行子 Agent（限深 1 层） |
| `internal/bot` | 常驻机器人业务层：白名单校验、聊天 `y/n/a` 审批与消息暂存、出错整轮回滚、定时任务驱动 |
| `internal/web` | 内嵌单页开发者控制台、SSE 流式增量输出、浅色/深色主题切换、顶栏多会话新建/切换/删除、运行中「停止」取消按钮、Trace 树 / 流程图 / 原始消息三视图 + 可拖拽详情检查器、`-demo` 模拟模式 |

## 目录结构

```text
cmd/
  nano/main.go              # CLI 交互入口（REPL）
  nano-web/main.go          # 本地 Web Execution Console 入口（-demo / -port / -host）
  nano-feishu/main.go       # 飞书长连接（WebSocket）Bot + 定时调度入口
  demo-mcp-server/main.go   # 纯标准库 stdio MCP 示例服务端（now / word_count）
internal/
  llm/                      # OpenAI 兼容模型客户端与 TLS 集成测试
  fsutil/                   # 路径安全、原子写入与 rune 工具函数
  channel/                  # 通用消息渠道接口
    feishu/                 # 飞书 WebSocket 长连接渠道实现与测试
  policy/                   # 三关权限策略与终端确认
  tool/                     # 工具注册表、内置工具（含编辑/检索/分页/进程组强杀）与 stdio/HTTP MCP 客户端
  memory/                   # 上下文压缩、多会话持久化与列举校验、MEMORY.md 与历史检索
  skill/                    # AGENTS.md 与 SKILL.md 按需加载
  scheduler/                # 定时任务与心跳调度器
  engine/                   # 核心运行时引擎、计划模式、子 Agent 与集成测试
  bot/                      # 通用 Bot 逻辑与端到端测试
  web/                      # Web 控制台后端、内嵌前端（index.html）与演示模式
```

## 配置与环境变量

`cmd/nano`、`cmd/nano-web`、`cmd/nano-feishu` 启动时均会自动尝试加载项目根目录的 `.env`（不存在则忽略），也可直接通过系统环境变量传入。

| 变量 | 说明 | 默认值 |
| :--- | :--- | :--- |
| `API_KEY` | 模型密钥 | 必填 |
| `BASE_URL` | OpenAI 兼容接口地址 | `https://dashscope.aliyuncs.com/compatible-mode/v1` |
| `MODEL` | 模型名称 | `qwen-plus` |
| `NANO_WORKSPACE` | Agent 允许操作的工作区目录 | 启动目录 |
| `NANO_STATE_DIR` | 状态目录（会话、任务、MCP 配置、长期记忆，位于工作区外） | `~/.nano-agent` |
| `PORT` | Web 控制台默认端口（可被 `-port` 覆盖） | `8765` |
| `FEISHU_APP_ID` | 飞书自建应用 App ID（`nano-feishu` 必填） | - |
| `FEISHU_APP_SECRET` | 飞书自建应用 App Secret（`nano-feishu` 必填） | - |
| `FEISHU_ALLOWED_USERS` | 允许访问的飞书 `open_id`，逗号分隔（为空时默认拒绝所有消息） | - |

## 快速开始

### 1. Web Execution Console

```bash
# 演示模式：自动隔离临时目录，运行 sysinfo.go 模拟任务（无需 API Key）
go run ./cmd/nano-web -demo

# 真实模式（默认监听 http://127.0.0.1:8765）
go run ./cmd/nano-web
```

右侧面板支持在 **Trace 树**（层级与迷你耗时条）、**流程图**（`System -> User -> LLM -> Tool -> Loop`，含子 Agent 嵌套子流程）与 **原始消息** 之间切换，点击任意节点可在底部检查器查看输入/输出及该次调用发送的完整消息列表。

### 2. CLI 终端

```bash
go run ./cmd/nano
```

支持 `/plan <任务>` 进入只读计划模式，`exit` / `quit` 退出；有副作用的操作在交互终端中会提示 `[y]允许 / [n]拒绝`。

### 3. 飞书长连接 Bot

无需公网 IP、域名或 Webhook：

1. 在飞书开放平台创建企业自建应用，添加「机器人」能力并开通 `im:message`、`im:message:send_as_bot`、`im:message.p2p_msg:readonly`。
2. 在 `.env` 配置 `FEISHU_APP_ID` 与 `FEISHU_APP_SECRET` 后启动，等待输出 `[client ready]`：
   ```bash
   go run ./cmd/nano-feishu
   ```
3. 在「事件与回调 -> 事件配置」选择「使用长连接接收事件」保存，添加 `im.message.receive_v1`；如需点击互动卡片按钮审批，在「回调配置」中选择「使用长连接接收回调」并添加 `card.action.trigger`（未配置时仍支持直接回复 `y / n 原因 / a`），然后创建并发布应用版本。
4. 私聊机器人发一句话，从终端日志 `[忽略] 非白名单用户 ou_xxx` 复制 `open_id` 填入 `.env` 的 `FEISHU_ALLOWED_USERS` 后重启。

### 4. 接入 MCP 服务端

在 `~/.nano-agent/mcp.json`（或 `$NANO_STATE_DIR/mcp.json`）中配置，同时兼容 `"servers"` 与 `"mcpServers"` 顶层键名，支持 **stdio** 与 **Streamable HTTP（JSON / SSE）** 两种传输，并自动展开 `${ENV_VAR}` 占位符（避免在配置中写入明文 Token）：

```json
{
  "servers": {
    "demo": {
      "command": "go",
      "args": ["run", "./cmd/demo-mcp-server"],
      "safe_tools": ["now", "word_count"]
    },
    "remote-http": {
      "type": "http",
      "url": "http://127.0.0.1:5225/mcp",
      "headers": {
        "Authorization": "Bearer ${MCP_API_TOKEN}"
      },
      "safe_tools": ["list_tables", "query"],
      "lazy": true
    }
  }
}
```

- 未列入 `safe_tools` 的 MCP 工具默认均需人工确认。
- 当单个 MCP 服务器的工具数超过 `5` 个（或显式设置 `"lazy": true`）时，自动启用**按需加载**：仅将轻量目录索引注入系统提示词，由模型通过 `load_mcp_tools` 按需激活到当前会话。

## 测试与构建

```bash
go test -v -race ./...
go vet ./...
go build ./...
```
