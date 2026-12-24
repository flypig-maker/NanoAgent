// 三关权限策略引擎：硬规则 -> 风险分级与计划模式 -> 人工确认。
package policy

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"nanoagent/internal/fsutil"
)

// Risk 表示工具的风险等级。
type Risk string

const (
	RiskSafe    Risk = "safe"    // 只读操作：直接放行
	RiskConfirm Risk = "confirm" // 有副作用：必须经过人工确认
	RiskDeny    Risk = "deny"    // 策略禁用：永远拒绝
)

// DefaultToolRisk 返回内置工具的风险登记表；未登记的工具默认按 RiskConfirm 处理。
func DefaultToolRisk() map[string]Risk {
	return map[string]Risk{
		"list_dir":          RiskSafe,
		"read_file":         RiskSafe,
		"grep_search":       RiskSafe,
		"find_files":        RiskSafe,
		"load_skill":        RiskSafe,
		"load_mcp_tools":    RiskSafe,
		"list_tasks":        RiskSafe,
		"delegate":          RiskSafe,
		"delegate_parallel": RiskSafe,
		"update_plan":       RiskSafe,
		"search_sessions":   RiskSafe,

		"write_file":    RiskConfirm,
		"edit_file":     RiskConfirm,
		"run_shell":     RiskConfirm,
		"fetch_url":     RiskConfirm,
		"schedule_task": RiskConfirm,
		"cancel_task":   RiskConfirm,
		"submit_plan":   RiskConfirm,
		"remember":      RiskConfirm,
	}
}

// Rememberable 列出允许“本次会话一直允许”的工具。
var Rememberable = map[string]bool{
	"write_file": true,
	"edit_file":  true,
}

var shellDenyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\brm\s+(-[a-zA-Z]*[rf][a-zA-Z]*\s+)+(/|~|\*)`),
	regexp.MustCompile(`\bsudo\b`),
	regexp.MustCompile(`\bmkfs\b`),
	regexp.MustCompile(`\bdd\s+if=`),
	regexp.MustCompile(`:\(\)\s*\{`),
	regexp.MustCompile(`(curl|wget)\b.*\|\s*(sh|bash)\b`),
	regexp.MustCompile(`>\s*/dev/sd`),
}

// Decision 表示 Manager.Check 的判定结果。
type Decision struct {
	Allowed bool
	Reason  string
}

// AskFunc 是可注入的确认回调函数；返回 "y" / "n" / "a" 与可选拒绝原因。
type AskFunc func(name string, args map[string]any) (answer string, note string)

func indentLines(s, prefix string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = prefix + line
		}
	}
	return strings.Join(lines, "\n")
}

// RenderCall 将即将执行的真实参数格式化给用户审阅。
func RenderCall(name string, args map[string]any, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 400
	}
	switch name {
	case "run_shell":
		return fmt.Sprintf("  $ %s", fsutil.ArgString(args, "command"))
	case "write_file":
		content := fsutil.ArgString(args, "content")
		preview := content
		if total := fsutil.RuneLen(content); total > maxChars {
			preview = fsutil.TruncateRunes(content, maxChars) + fmt.Sprintf("\n...（已截断，共 %d 字符）", total)
		}
		return fmt.Sprintf("  路径：%s\n%s", fsutil.ArgString(args, "path"), indentLines(preview, "    "))
	case "edit_file":
		oldText := fsutil.ArgString(args, "old_text")
		newText := fsutil.ArgString(args, "new_text")
		if total := fsutil.RuneLen(oldText); total > maxChars {
			oldText = fsutil.TruncateRunes(oldText, maxChars) + fmt.Sprintf("\n...（已截断，共 %d 字符）", total)
		}
		if total := fsutil.RuneLen(newText); total > maxChars {
			newText = fsutil.TruncateRunes(newText, maxChars) + fmt.Sprintf("\n...（已截断，共 %d 字符）", total)
		}
		return fmt.Sprintf("  路径：%s\n  --- 原文\n%s\n  +++ 新文\n%s",
			fsutil.ArgString(args, "path"),
			indentLines(oldText, "    "),
			indentLines(newText, "    "),
		)
	case "submit_plan":
		return indentLines(fsutil.ArgString(args, "plan"), "  ")
	case "remember":
		old := ""
		if v := fsutil.ArgString(args, "old"); v != "" {
			old = fmt.Sprintf("\n  匹配片段：%s", v)
		}
		return fmt.Sprintf("  %s：%s%s", fsutil.ArgString(args, "action"), fsutil.ArgString(args, "text"), old)
	default:
		return fmt.Sprintf("  %v", args)
	}
}

// Manager 是并发安全的权限管理器，按“硬规则 -> 风险与计划模式 -> 人工确认”三关校验工具调用。
type Manager struct {
	mu            sync.RWMutex
	workspace     string
	skillsDir     string
	riskLookup    func(string) Risk
	alwaysAllowed map[string]bool
	mode          string // "normal" 或 "plan"
	ask           AskFunc
}

// NewManager 创建绑定到 workspace 的权限管理器。
func NewManager(workspace string, riskLookup func(string) Risk, ask AskFunc) *Manager {
	ws, err := fsutil.EvalPath(workspace)
	if err != nil {
		ws = workspace
	}
	if riskLookup == nil {
		table := DefaultToolRisk()
		riskLookup = func(name string) Risk {
			if r, ok := table[name]; ok {
				return r
			}
			return RiskConfirm
		}
	}
	if ask == nil {
		ask = askTerminal
	}
	return &Manager{
		workspace:     ws,
		skillsDir:     filepath.Join(ws, "skills"),
		riskLookup:    riskLookup,
		alwaysAllowed: make(map[string]bool),
		mode:          "normal",
		ask:           ask,
	}
}

// Mode 返回当前权限模式（"normal" 或 "plan"）。
func (m *Manager) Mode() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mode
}

// SetMode 切换权限模式（"normal" 或 "plan"）。
func (m *Manager) SetMode(mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mode = mode
}

// Ask 返回当前注入的确认回调函数。
func (m *Manager) Ask() AskFunc {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.ask
}

// Check 对一次工具调用依次执行三关权限检查。
func (m *Manager) Check(name string, args map[string]any) Decision {
	if reason := m.hardLimits(name, args); reason != "" {
		return Decision{Allowed: false, Reason: reason}
	}

	risk := m.riskLookup(name)
	if risk == "" {
		risk = RiskConfirm
	}
	if risk == RiskDeny {
		return Decision{Allowed: false, Reason: fmt.Sprintf("策略已禁用工具 %s。", name)}
	}

	m.mu.RLock()
	mode := m.mode
	always := m.alwaysAllowed[name]
	ask := m.ask
	m.mu.RUnlock()

	if mode == "plan" && risk != RiskSafe && name != "submit_plan" {
		return Decision{
			Allowed: false,
			Reason:  "当前处于只读计划模式，仅允许查询与分析。方案确定后请调用 submit_plan 等待用户批准。",
		}
	}
	if risk == RiskSafe || always {
		return Decision{Allowed: true}
	}

	return m.confirm(name, args, ask)
}

func (m *Manager) hardLimits(name string, args map[string]any) string {
	switch name {
	case "read_file", "write_file", "edit_file", "list_dir", "grep_search", "find_files":
		pathStr := fsutil.ArgStringDefault(args, "path", ".")
		resolved, ok := fsutil.ResolveInWorkspace(m.workspace, pathStr)
		if !ok {
			return fmt.Sprintf("路径 %q 超出工作区边界 %s，禁止访问。", pathStr, m.workspace)
		}
		if (name == "write_file" || name == "edit_file") && fsutil.IsRelativeTo(resolved, m.skillsDir) {
			return "skills/ 目录受保护为只读，不允许通过工具修改。"
		}
	case "run_shell":
		cmd := fsutil.ArgString(args, "command")
		for _, pat := range shellDenyPatterns {
			if pat.MatchString(cmd) {
				return fmt.Sprintf("命令命中高危规则，已被策略拦截：%q", cmd)
			}
		}
	}
	return ""
}

func (m *Manager) confirm(name string, args map[string]any, ask AskFunc) Decision {
	answer, note := ask(name, args)
	answer = strings.ToLower(strings.TrimSpace(answer))

	if answer == "a" && Rememberable[name] {
		m.mu.Lock()
		m.alwaysAllowed[name] = true
		m.mu.Unlock()
		return Decision{Allowed: true}
	}
	if answer == "y" || answer == "a" {
		return Decision{Allowed: true}
	}

	msg := "用户拒绝执行该操作。"
	if note != "" {
		msg += fmt.Sprintf("说明：%s。", note)
	}
	msg += "请勿重复发起相同调用；改为说明意图或采用其他方案。"
	return Decision{Allowed: false, Reason: msg}
}

func askTerminal(name string, args map[string]any) (string, string) {
	fi, err := os.Stdin.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) == 0 {
		return "n", "当前是非交互环境，无法确认"
	}

	fmt.Printf("\n[权限确认] 工具：%s\n", name)
	fmt.Println(RenderCall(name, args, 400))
	options := "[y]允许 / [n]拒绝"
	if Rememberable[name] {
		options += " / [a]本会话一直允许"
	}

	reader := bufio.NewReader(os.Stdin)
	var ans string
	for {
		fmt.Printf("%s > ", options)
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return "n", "输入已关闭"
		}
		ans = strings.ToLower(strings.TrimSpace(line))
		if ans == "y" || ans == "n" || (ans == "a" && Rememberable[name]) {
			break
		}
	}

	note := ""
	if ans == "n" {
		fmt.Print("拒绝原因（可选，回车跳过）> ")
		line, _ := reader.ReadString('\n')
		note = strings.TrimSpace(line)
	}
	return ans, note
}
