// 核心编排引擎：聚合工具注册表、权限策略、上下文管理、技能、记忆、MCP、子 Agent 与定时调度。
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"nanoagent/internal/fsutil"
	"nanoagent/internal/llm"
	"nanoagent/internal/memory"
	"nanoagent/internal/policy"
	"nanoagent/internal/scheduler"
	"nanoagent/internal/skill"
	"nanoagent/internal/tool"
)

// BaseSystem 是 NanoAgent 的基础系统提示词。
const BaseSystem = "你是 NanoAgent，一个运行在本地工作区内的 Go 工程助手。请按需调用工具收集信息、执行改动并验证结果，完成后给出清晰简洁的结论。"

const (
	LoopWarnThreshold    = 3 // 连续重复相同工具调用达到此次数时注入纠偏提示
	LoopBreakThreshold   = 5 // 连续重复相同工具调用达到此次数时熔断停止
	ErrorWarnThreshold   = 4 // 连续工具报错达到此次数时注入纠偏提示
	ErrorBreakThreshold  = 6 // 连续工具报错达到此次数时熔断停止
	maxLazyActivateBatch = 8
)

type lazyToolInfo struct {
	Server   string
	ToolName string
	FullName string
	Summary  string
}

type runContextKey struct{}

type runContext struct {
	Session  *Session
	Client   llm.Client
	Model    string
	Log      func(string)
	OnDelta  func(llm.StreamDelta)
	ChatID   string
	MaxSteps int
}

func runContextFrom(ctx context.Context) *runContext {
	if ctx == nil {
		return nil
	}
	rc, _ := ctx.Value(runContextKey{}).(*runContext)
	return rc
}

// CurrentSessionInfo 从 ctx 返回当前运行的会话名与嵌套深度（主 Agent 为 0，子 Agent 为 1）。
func CurrentSessionInfo(ctx context.Context) (name string, depth int) {
	rc := runContextFrom(ctx)
	if rc == nil || rc.Session == nil {
		return "?", 0
	}
	return rc.Session.Name, rc.Session.Depth
}

func withRunContext(ctx context.Context, rc *runContext) context.Context {
	return context.WithValue(ctx, runContextKey{}, rc)
}

// RunOption 按次覆盖 Engine.Run 的运行参数。
type RunOption func(*runContext)

func WithModel(model string) RunOption {
	return func(rc *runContext) {
		if model != "" {
			rc.Model = model
		}
	}
}

func WithLog(log func(string)) RunOption {
	return func(rc *runContext) {
		if log != nil {
			rc.Log = log
		}
	}
}

func WithMaxSteps(steps int) RunOption {
	return func(rc *runContext) {
		if steps > 0 {
			rc.MaxSteps = steps
		}
	}
}

func WithChatID(chatID string) RunOption {
	return func(rc *runContext) {
		rc.ChatID = chatID
	}
}

// WithDelta 注册流式增量回调；若客户端实现 llm.StreamClient 则自动启用流式调用。
func WithDelta(fn func(llm.StreamDelta)) RunOption {
	return func(rc *runContext) {
		rc.OnDelta = fn
	}
}

// Engine 聚合 NanoAgent 全部子系统并驱动主循环。
type Engine struct {
	Config    Config
	Registry  *tool.Registry
	Scheduler *scheduler.Scheduler
	Memory    *memory.Store

	// 可选的观测钩子（供 Web 调试端订阅工具起止事件）。
	OnToolStart func(ctx context.Context, call llm.ToolCall)
	OnToolEnd   func(ctx context.Context, call llm.ToolCall, result string, denied bool)

	riskMu    sync.RWMutex
	riskTable map[string]policy.Risk

	mcpMu      sync.Mutex
	mcpServers map[string]*tool.MCPServer
	lazyTools  map[string]lazyToolInfo
	lazyOrder  []string
}

// New 创建 Engine 并注册全部内置工具。
func New(cfg Config) *Engine {
	cfg.normalize()
	e := &Engine{
		Config:     cfg,
		Registry:   tool.NewRegistry(),
		Scheduler:  scheduler.New(filepath.Join(cfg.StateDir, "tasks.json"), nil),
		Memory:     memory.NewStore(cfg.StateDir),
		riskTable:  policy.DefaultToolRisk(),
		mcpServers: make(map[string]*tool.MCPServer),
		lazyTools:  make(map[string]lazyToolInfo),
	}

	tool.RegisterBuiltins(e.Registry, cfg.Workspace)
	e.registerSkillTools()
	e.registerMCPTools()
	e.registerSchedulerTools()
	e.registerSubagentTools()
	e.registerPlanningTools()
	e.registerMemoryTools()
	return e
}

// Close 释放受管外部资源（所有已启动的 MCP 子进程）。
func (e *Engine) Close() {
	e.CloseMCPServers()
}

// ToolRisk 查询工具风险等级；未登记的工具一律按 policy.RiskConfirm 处理。
func (e *Engine) ToolRisk(name string) policy.Risk {
	e.riskMu.RLock()
	defer e.riskMu.RUnlock()
	if r, ok := e.riskTable[name]; ok {
		return r
	}
	return policy.RiskConfirm
}

// SetToolRisk 动态设置工具风险等级。
func (e *Engine) SetToolRisk(name string, risk policy.Risk) {
	e.riskMu.Lock()
	defer e.riskMu.Unlock()
	e.riskTable[name] = risk
}

// BuildSystem 组装会话启动时的系统提示词快照。
func (e *Engine) BuildSystem() string {
	return BaseSystem +
		skill.LoadProjectNotes(e.Config.Workspace) +
		skill.RenderIndex(e.Config.Workspace, e.Config.Log) +
		e.renderLazyMCPIndex() +
		e.Memory.RenderSection()
}

func (e *Engine) hasLazyTools() bool {
	e.mcpMu.Lock()
	defer e.mcpMu.Unlock()
	return len(e.lazyOrder) > 0
}

// IsLazyTool 判断指定工具是否属于按需加载的 MCP 工具。
func (e *Engine) IsLazyTool(name string) bool {
	e.mcpMu.Lock()
	defer e.mcpMu.Unlock()
	_, ok := e.lazyTools[name]
	return ok
}

func (e *Engine) renderLazyMCPIndex() string {
	e.mcpMu.Lock()
	if len(e.lazyOrder) == 0 {
		e.mcpMu.Unlock()
		return ""
	}
	order := append([]string(nil), e.lazyOrder...)
	infos := make(map[string]lazyToolInfo, len(e.lazyTools))
	for k, v := range e.lazyTools {
		infos[k] = v
	}
	e.mcpMu.Unlock()

	var serverOrder []string
	grouped := make(map[string][]lazyToolInfo)
	for _, full := range order {
		info := infos[full]
		if _, ok := grouped[info.Server]; !ok {
			serverOrder = append(serverOrder, info.Server)
		}
		grouped[info.Server] = append(grouped[info.Server], info)
	}

	var b strings.Builder
	b.WriteString("\n\n## 按需加载的 MCP 工具\n以下外部工具未预装进当前工具 Schema（节省上下文）。使用前请先调用 `load_mcp_tools`（可按 names 或 query 匹配）激活所需工具：\n")
	for _, srv := range serverOrder {
		fmt.Fprintf(&b, "\n### %s\n", srv)
		for _, info := range grouped[srv] {
			if info.Summary != "" {
				fmt.Fprintf(&b, "- `%s`：%s\n", info.FullName, info.Summary)
			} else {
				fmt.Fprintf(&b, "- `%s`\n", info.FullName)
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// MCPConfigFile 返回位于 StateDir 下的 mcp.json 路径。
func (e *Engine) MCPConfigFile() string {
	return filepath.Join(e.Config.StateDir, "mcp.json")
}

// RegisterMCPServer 将 server 工具以默认立即加载方式注册到引擎注册表，并对 safeTools 标记为 RiskSafe。
func (e *Engine) RegisterMCPServer(server *tool.MCPServer, safeTools map[string]bool) (int, error) {
	eager := false
	count, _, err := e.RegisterMCPServerWithOptions(server, safeTools, &eager)
	return count, err
}

// RegisterMCPServerWithOptions 注册 MCP 工具，并按 lazyOpt（nil 时超过 LazyMCPThreshold 自动启用）决定是否按需加载。
func (e *Engine) RegisterMCPServerWithOptions(server *tool.MCPServer, safeTools map[string]bool, lazyOpt *bool) (int, bool, error) {
	tools, err := server.ListTools()
	if err != nil {
		return 0, false, err
	}
	count := tool.RegisterMCPTools(e.Registry, server, tools, safeTools, func(full string) {
		e.SetToolRisk(full, policy.RiskSafe)
	})
	spec := tool.MCPServerConfig{Lazy: lazyOpt}
	lazy := spec.ShouldLazy(count)

	e.mcpMu.Lock()
	e.mcpServers[server.Name] = server
	if lazy {
		for _, t := range tools {
			full := fmt.Sprintf("mcp__%s__%s", server.Name, t.Name)
			firstLine := strings.SplitN(strings.TrimSpace(t.Description), "\n", 2)[0]
			summary := fsutil.TruncateRunes(firstLine, 80)
			if _, exists := e.lazyTools[full]; !exists {
				e.lazyOrder = append(e.lazyOrder, full)
			}
			e.lazyTools[full] = lazyToolInfo{
				Server:   server.Name,
				ToolName: t.Name,
				FullName: full,
				Summary:  summary,
			}
		}
	}
	e.mcpMu.Unlock()
	return count, lazy, nil
}

// LoadMCPServers 读取 mcp.json 并逐个启动接入；单个失败不影响其他服务器。
func (e *Engine) LoadMCPServers(configPath string, log func(string)) {
	if configPath == "" {
		configPath = e.MCPConfigFile()
	}
	if log == nil {
		log = e.Config.Log
	}
	cfg, err := tool.LoadMCPConfig(configPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && log != nil {
			log(fmt.Sprintf("[MCP] 读取配置失败：%v", err))
		}
		return
	}

	for name, spec := range cfg.Servers {
		var (
			srv *tool.MCPServer
			err error
		)
		if spec.IsHTTP() {
			srv, err = tool.StartHTTPMCPServer(name, spec.URL, spec.Headers)
		} else {
			srv, err = tool.StartMCPServer(name, spec.Command, spec.Args, spec.Env)
		}
		if err != nil {
			if log != nil {
				log(fmt.Sprintf("[MCP] %s 启动失败：%v", name, err))
			}
			continue
		}
		if _, err := srv.Initialize(); err != nil {
			srv.Close()
			if log != nil {
				log(fmt.Sprintf("[MCP] %s 启动失败：%v", name, err))
			}
			continue
		}
		safe := make(map[string]bool, len(spec.SafeTools))
		for _, st := range spec.SafeTools {
			safe[st] = true
		}
		count, lazy, err := e.RegisterMCPServerWithOptions(srv, safe, spec.Lazy)
		if err != nil {
			srv.Close()
			if log != nil {
				log(fmt.Sprintf("[MCP] %s 启动失败：%v", name, err))
			}
			continue
		}
		if log != nil {
			if lazy {
				log(fmt.Sprintf("[MCP] %s：已接入 %d 个工具（按需加载）", name, count))
			} else {
				log(fmt.Sprintf("[MCP] %s：已接入 %d 个工具", name, count))
			}
		}
	}
}

// CloseMCPServers 关闭全部已连接的 MCP 子进程。
func (e *Engine) CloseMCPServers() {
	e.mcpMu.Lock()
	servers := make([]*tool.MCPServer, 0, len(e.mcpServers))
	for name, s := range e.mcpServers {
		servers = append(servers, s)
		delete(e.mcpServers, name)
	}
	e.mcpMu.Unlock()
	for _, s := range servers {
		s.Close()
	}
}

func (e *Engine) registerSkillTools() {
	e.Registry.Register(
		"load_skill",
		"读取指定技能的完整规范文档。任务与「可用技能」列表匹配时调用。",
		tool.StringParams(map[string]string{"name": "技能名"}),
		func(ctx context.Context, args map[string]any) (string, error) {
			return skill.LoadBody(e.Config.Workspace, fsutil.ArgString(args, "name"), e.Config.Log), nil
		},
	)
}

func (e *Engine) registerMCPTools() {
	e.Registry.Register(
		"load_mcp_tools",
		fmt.Sprintf("按名称或关键词激活按需加载的 MCP 工具到当前会话（单次最多激活 %d 个），激活后即可在下一轮直接调用。", maxLazyActivateBatch),
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"names": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "要激活的 MCP 工具全名（或原名）列表",
				},
				"query": map[string]any{
					"type":        "string",
					"description": "按关键词搜索并激活匹配的 MCP 工具（不区分大小写）",
				},
			},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			rc := runContextFrom(ctx)
			if rc == nil || rc.Session == nil {
				return "Error: 仅在 Agent 运行时可用", nil
			}
			var wanted []string
			switch raw := args["names"].(type) {
			case []any:
				for _, item := range raw {
					if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
						wanted = append(wanted, s)
					}
				}
			case []string:
				for _, s := range raw {
					if s = strings.TrimSpace(s); s != "" {
						wanted = append(wanted, s)
					}
				}
			}
			query := strings.ToLower(strings.TrimSpace(fsutil.ArgString(args, "query")))
			if len(wanted) == 0 && query == "" {
				return "Error: 请至少提供 names 或 query 参数", nil
			}

			e.mcpMu.Lock()
			order := append([]string(nil), e.lazyOrder...)
			infos := make(map[string]lazyToolInfo, len(e.lazyTools))
			for k, v := range e.lazyTools {
				infos[k] = v
			}
			e.mcpMu.Unlock()

			if len(order) == 0 {
				return "当前没有按需加载的 MCP 工具。", nil
			}

			seen := make(map[string]bool)
			var matched []string
			var denied []string
			addCandidate := func(full string) {
				if seen[full] || len(matched) >= maxLazyActivateBatch {
					return
				}
				seen[full] = true
				if rc.Session.AllowedTools != nil && !rc.Session.AllowedTools[full] {
					denied = append(denied, full)
					return
				}
				matched = append(matched, full)
			}

			for _, w := range wanted {
				if _, ok := infos[w]; ok {
					addCandidate(w)
					continue
				}
				for _, full := range order {
					if infos[full].ToolName == w {
						addCandidate(full)
					}
				}
			}
			if query != "" {
				terms := strings.Fields(query)
				for _, full := range order {
					info := infos[full]
					hay := strings.ToLower(info.FullName + " " + info.Server + " " + info.Summary)
					allHit := true
					for _, t := range terms {
						if !strings.Contains(hay, t) {
							allHit = false
							break
						}
					}
					if allHit {
						addCandidate(full)
					}
				}
			}

			if len(matched) == 0 {
				if len(denied) > 0 {
					return fmt.Sprintf("Error: 匹配到的工具在当前会话未获授权：%s", strings.Join(denied, ", ")), nil
				}
				return "未匹配到符合条件的按需 MCP 工具，请检查系统提示词中的工具列表。", nil
			}

			var lines []string
			for _, full := range matched {
				rc.Session.ActivateLazyTool(full)
				risk := e.ToolRisk(full)
				riskNote := "需审批"
				if risk == policy.RiskSafe {
					riskNote = "只读免批"
				}
				lines = append(lines, fmt.Sprintf("- %s（%s）", full, riskNote))
			}
			out := fmt.Sprintf("已激活 %d 个 MCP 工具，下一轮可直接调用：\n%s", len(matched), strings.Join(lines, "\n"))
			if len(denied) > 0 {
				out += fmt.Sprintf("\n（已跳过当前会话无权限的工具：%s）", strings.Join(denied, ", "))
			}
			return out, nil
		},
	)
}

func (e *Engine) registerSchedulerTools() {
	e.Registry.Register(
		"schedule_task",
		"创建定时任务，到期后在无人值守模式下执行 prompt 并回推结果。spec 支持：every 30m / every 2h / daily 09:00。kind=heartbeat 表示巡检任务。allow 为逗号分隔的预授权工具，仅限 fetch_url、write_file。",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"spec":   map[string]any{"type": "string"},
				"prompt": map[string]any{"type": "string"},
				"kind":   map[string]any{"type": "string", "enum": []string{"task", "heartbeat"}},
				"allow":  map[string]any{"type": "string"},
			},
			"required": []string{"spec", "prompt"},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			rc := runContextFrom(ctx)
			if rc == nil || rc.ChatID == "" {
				return "Error: 仅在聊天渠道会话内支持创建定时任务", nil
			}
			spec := fsutil.ArgString(args, "spec")
			prompt := fsutil.ArgString(args, "prompt")
			kind := fsutil.ArgStringDefault(args, "kind", "task")
			allowStr := fsutil.ArgString(args, "allow")
			var allow []string
			for _, part := range strings.Split(allowStr, ",") {
				if p := strings.TrimSpace(part); p != "" {
					allow = append(allow, p)
				}
			}
			task, err := e.Scheduler.Add(spec, prompt, rc.ChatID, allow, kind)
			if err != nil {
				if errors.Is(err, os.ErrPermission) {
					return "", err
				}
				return fmt.Sprintf("Error: %s", err.Error()), nil
			}
			return fmt.Sprintf("已创建任务 %s，下次执行：%s", task.ID, task.NextRun), nil
		},
	)

	e.Registry.Register(
		"list_tasks",
		"列出当前聊天的所有定时任务。",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(ctx context.Context, args map[string]any) (string, error) {
			var chatID string
			if rc := runContextFrom(ctx); rc != nil {
				chatID = rc.ChatID
			}
			var filtered []scheduler.Task
			for _, t := range e.Scheduler.Tasks() {
				if t.ChatID == chatID {
					filtered = append(filtered, t)
				}
			}
			return scheduler.FormatTasks(filtered), nil
		},
	)

	e.Registry.Register(
		"cancel_task",
		"取消指定的定时任务。",
		tool.StringParams(map[string]string{"task_id": "任务 ID"}),
		func(ctx context.Context, args map[string]any) (string, error) {
			var chatID string
			if rc := runContextFrom(ctx); rc != nil {
				chatID = rc.ChatID
			}
			taskID := fsutil.ArgString(args, "task_id")
			if e.Scheduler.Remove(taskID, chatID) {
				return fmt.Sprintf("已取消 %s", taskID), nil
			}
			return fmt.Sprintf("Error: 未找到任务 %s", taskID), nil
		},
	)
}

func (e *Engine) registerMemoryTools() {
	e.Registry.Register(
		"remember",
		"更新跨会话长期记忆。仅记录稳定事实（偏好、约定、长期约束）。action=add 新增；replace/remove 通过 old 唯一定位条目。每次修改均需用户确认。",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"add", "replace", "remove"}},
				"text":   map[string]any{"type": "string", "description": "要记下的内容"},
				"old":    map[string]any{"type": "string", "description": "replace / remove 的定位片段"},
			},
			"required": []string{"action"},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			return e.Memory.Remember(
				fsutil.ArgString(args, "action"),
				fsutil.ArgString(args, "text"),
				fsutil.ArgString(args, "old"),
			), nil
		},
	)

	e.Registry.Register(
		"search_sessions",
		"按关键词检索历史会话原文（空格分隔多词，AND 匹配）。",
		tool.StringParams(map[string]string{"query": "检索关键词"}),
		func(ctx context.Context, args map[string]any) (string, error) {
			return e.Memory.SearchSessions(fsutil.ArgString(args, "query")), nil
		},
	)
}

// SessionOptions 配置新建 Session 的行为。
type SessionOptions struct {
	Ask     policy.AskFunc
	Persist bool
	Tools   map[string]bool
	System  string
	Depth   int
}

// Session 表示一个独立会话，持有消息历史、权限管理器、token 统计、按需工具激活态和待办计划。
type Session struct {
	Name         string
	Persist      bool
	AllowedTools map[string]bool
	Depth        int
	Messages     []llm.Message
	Perms        *policy.Manager
	PromptTokens int
	Plan         []PlanStep

	lazyMu     sync.RWMutex
	activeLazy map[string]bool
	eng        *Engine
}

// ActivateLazyTool 在当前会话中激活指定的按需加载 MCP 工具。
func (s *Session) ActivateLazyTool(name string) {
	s.lazyMu.Lock()
	if s.activeLazy == nil {
		s.activeLazy = make(map[string]bool)
	}
	s.activeLazy[name] = true
	s.lazyMu.Unlock()
}

// IsLazyToolActive 判断指定按需加载工具是否已在当前会话激活。
func (s *Session) IsLazyToolActive(name string) bool {
	s.lazyMu.RLock()
	defer s.lazyMu.RUnlock()
	return s.activeLazy[name]
}

// NewSession 创建或恢复绑定到 e 的会话。
func (e *Engine) NewSession(name string, opts SessionOptions) *Session {
	var messages []llm.Message
	if opts.Persist {
		if saved, err := memory.LoadSession(e.Config.StateDir, name); err == nil && len(saved) > 0 {
			messages = saved
		}
	}
	if len(messages) == 0 {
		messages = []llm.Message{llm.SystemMessage("")}
	}
	sysPrompt := opts.System
	if sysPrompt == "" {
		sysPrompt = e.BuildSystem()
	}
	messages[0] = llm.SystemMessage(sysPrompt)

	var allowed map[string]bool
	if opts.Tools != nil {
		allowed = make(map[string]bool, len(opts.Tools))
		for k, v := range opts.Tools {
			if v {
				allowed[k] = true
			}
		}
	}

	return &Session{
		Name:         name,
		Persist:      opts.Persist,
		AllowedTools: allowed,
		Depth:        opts.Depth,
		Messages:     messages,
		Perms:        policy.NewManager(e.Config.Workspace, e.ToolRisk, opts.Ask),
		eng:          e,
	}
}

// Schemas 返回该会话允许模型看到的工具 Schema 列表（跳过未激活的按需 MCP 工具）。
func (s *Session) Schemas() []llm.ToolSchema {
	all := s.eng.Registry.Schemas()
	hasLazy := s.eng.hasLazyTools()
	out := make([]llm.ToolSchema, 0, len(all))
	for _, sc := range all {
		name := sc.Function.Name
		if name == "load_mcp_tools" && !hasLazy {
			continue
		}
		if s.AllowedTools != nil && !s.AllowedTools[name] {
			continue
		}
		if s.eng.IsLazyTool(name) && !s.IsLazyToolActive(name) {
			continue
		}
		out = append(out, sc)
	}
	return out
}

// Save 在启用持久化时将消息历史原子写盘。
func (s *Session) Save() error {
	if !s.Persist {
		return nil
	}
	return memory.SaveSession(s.eng.Config.StateDir, s.Name, s.Messages)
}

// HandleCall 执行单个工具调用前依次经过白名单校验、按需加载校验、JSON 容错解析、三关权限检查和统一执行器。
func (e *Engine) HandleCall(ctx context.Context, call llm.ToolCall, perms *policy.Manager, allowed map[string]bool) string {
	name := call.Function.Name
	if allowed != nil && !allowed[name] {
		return fmt.Sprintf("Error: 当前会话未授权工具 %s", name)
	}
	if e.IsLazyTool(name) {
		if rc := runContextFrom(ctx); rc != nil && rc.Session != nil && !rc.Session.IsLazyToolActive(name) {
			return fmt.Sprintf("Error: MCP 工具 %s 尚未加载，请先调用 load_mcp_tools 激活后再调用", name)
		}
	}

	rawArgs := strings.TrimSpace(call.Function.Arguments)
	if rawArgs == "" {
		rawArgs = "{}"
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return "Error: 参数不是合法的 JSON"
	}
	if args == nil {
		args = map[string]any{}
	}

	decision := perms.Check(name, args)
	if !decision.Allowed {
		return fmt.Sprintf("[权限拒绝] %s", decision.Reason)
	}

	return e.Registry.Execute(ctx, name, args)
}

// Run 围绕指定 session 执行一轮用户输入。
func (e *Engine) Run(ctx context.Context, session *Session, userInput string, client llm.Client, opts ...RunOption) (string, error) {
	rc := &runContext{
		Session:  session,
		Client:   client,
		Model:    e.Config.Model,
		Log:      e.Config.Log,
		MaxSteps: e.Config.MaxSteps,
	}
	if parent := runContextFrom(ctx); parent != nil {
		rc.ChatID = parent.ChatID
	}
	for _, opt := range opts {
		opt(rc)
	}
	return e.loop(withRunContext(ctx, rc), rc, userInput)
}

func isToolErrorOutput(result string) bool {
	return strings.HasPrefix(result, "Error:") ||
		strings.HasPrefix(result, "[权限拒绝]") ||
		strings.HasPrefix(result, "[错误]")
}

func (e *Engine) loop(ctx context.Context, rc *runContext, userInput string) (string, error) {
	session := rc.Session
	session.Messages = append(session.Messages, llm.UserMessage(userInput))

	var (
		lastCallSig       string
		repeatCount       int
		consecutiveErrors int
	)

	for step := 0; step < rc.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if session.PromptTokens > e.Config.HardLimit {
			compacted, err := memory.Compact(ctx, rc.Client, rc.Model, session.Messages)
			if err != nil {
				return "", err
			}
			session.Messages = compacted
		} else if session.PromptTokens > e.Config.SoftLimit {
			memory.ClearOldToolResults(session.Messages, memory.KeepRecentToolResults)
		}

		req := llm.ChatRequest{
			Model:    rc.Model,
			Messages: session.Messages,
			Tools:    session.Schemas(),
		}
		var (
			resp llm.ChatResponse
			err  error
		)
		if rc.OnDelta != nil {
			if sc, ok := rc.Client.(llm.StreamClient); ok {
				resp, err = sc.ChatStream(ctx, req, rc.OnDelta)
			} else {
				resp, err = rc.Client.Chat(ctx, req)
			}
		} else {
			resp, err = rc.Client.Chat(ctx, req)
		}
		if err != nil {
			return "", err
		}
		if resp.Usage.PromptTokens > 0 {
			session.PromptTokens = resp.Usage.PromptTokens
		} else {
			session.PromptTokens = 0
		}

		msg := resp.Message
		if msg.Role == "" {
			msg.Role = "assistant"
		}
		session.Messages = append(session.Messages, msg)

		if len(msg.ToolCalls) == 0 {
			return msg.Content, nil
		}

		for idx, call := range msg.ToolCalls {
			if err := ctx.Err(); err != nil {
				for _, pending := range msg.ToolCalls[idx:] {
					session.Messages = append(session.Messages, llm.ToolMessage(pending.ID, "[已取消] 用户中止了本轮执行"))
				}
				return "", err
			}
			if rc.Log != nil {
				rc.Log(fmt.Sprintf("-> %s(%s)", call.Function.Name, fsutil.TruncateRunes(call.Function.Arguments, 80)))
			}
			if e.OnToolStart != nil {
				e.OnToolStart(ctx, call)
			}
			result := e.HandleCall(ctx, call, session.Perms, session.AllowedTools)
			if e.OnToolEnd != nil {
				e.OnToolEnd(ctx, call, result, strings.HasPrefix(result, "[权限拒绝]"))
			}

			if err := ctx.Err(); err != nil {
				session.Messages = append(session.Messages, llm.ToolMessage(call.ID, "[已取消] 用户中止了本轮执行"))
				for _, pending := range msg.ToolCalls[idx+1:] {
					session.Messages = append(session.Messages, llm.ToolMessage(pending.ID, "[已取消] 用户中止了本轮执行"))
				}
				return "", err
			}

			sig := call.Function.Name + "\x00" + strings.TrimSpace(call.Function.Arguments)
			if sig == lastCallSig {
				repeatCount++
			} else {
				lastCallSig = sig
				repeatCount = 1
			}
			if isToolErrorOutput(result) {
				consecutiveErrors++
			} else {
				consecutiveErrors = 0
			}

			stored := memory.TruncateToolResult(result, memory.MaxToolChars)
			if repeatCount >= LoopWarnThreshold || consecutiveErrors >= ErrorWarnThreshold {
				stored += "\n[系统提示] 检测到你已连续重复相同调用/连续出错，请换一种思路或向用户说明阻塞原因，切勿继续原地重试。"
			}
			session.Messages = append(session.Messages, llm.ToolMessage(call.ID, stored))

			if repeatCount >= LoopBreakThreshold || consecutiveErrors >= ErrorBreakThreshold {
				for _, pending := range msg.ToolCalls[idx+1:] {
					session.Messages = append(session.Messages, llm.ToolMessage(pending.ID, "[已中止] 触发死循环保护，跳过后续调用"))
				}
				return "（检测到连续重复调用或持续报错，已触发死循环保护自动停止，请调整指令或换一种思路）", nil
			}
		}
	}
	return "（已达到最大步数限制，任务停止）", nil
}
