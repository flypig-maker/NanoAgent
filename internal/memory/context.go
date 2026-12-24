// 上下文三层瘦身策略与会话 JSON 持久化。
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"nanoagent/internal/fsutil"
	"nanoagent/internal/llm"
)

const (
	MaxToolChars          = 4000 // 单条工具结果入上下文前的字符上限（按 rune 计）
	KeepRecentToolResults = 3    // 折叠旧工具输出时原样保留最近几条
	KeepLastTurns         = 2    // 摘要压缩时原样保留最近几轮 user 对话
	Placeholder           = "[历史工具输出已折叠，如需原文请重新调用对应工具]"
)

// KeepPrefixes 标记免于被 ClearOldToolResults 折叠的工具结果前缀。
var KeepPrefixes = []string{"[skill]"}

// SummaryPrompt 是摘要压缩请求使用的系统提示词（调用时不传 Tools）。
const SummaryPrompt = `你负责压缩工程助手的历史对话，输出结构化的工作交接摘要。
要求：
1. 必须保留：当前目标、已修改或已检查的关键路径、关键命令与结论、待处理问题或阻塞项。
2. 省略：寒暄、重复确认、大段工具原文。
3. 使用简洁条目列表，总字数控制在 500 字以内，只输出摘要正文。`

// TruncateToolResult 按 rune 截断超长工具输出，保留首尾各一半（报错信息通常在末尾）。
func TruncateToolResult(text string, limit int) string {
	if limit <= 0 {
		limit = MaxToolChars
	}
	r := []rune(text)
	if len(r) <= limit {
		return text
	}
	half := limit / 2
	omitted := len(r) - limit
	return fmt.Sprintf("%s\n...[已省略中间 %d 字符]...\n%s", string(r[:half]), omitted, string(r[len(r)-half:]))
}

func hasKeepPrefix(content string) bool {
	for _, p := range KeepPrefixes {
		if strings.HasPrefix(content, p) {
			return true
		}
	}
	return false
}

// ClearOldToolResults 将最近 keep 条以外的旧 tool 消息内容替换为 Placeholder，
// 不删除消息本身，以保持 assistant.ToolCalls 与 tool_call_id 配对完整。
func ClearOldToolResults(messages []llm.Message, keep int) {
	var toolIdx []int
	for i, m := range messages {
		if m.Role == "tool" && !hasKeepPrefix(m.Content) {
			toolIdx = append(toolIdx, i)
		}
	}
	var old []int
	if keep > 0 {
		if len(toolIdx) <= keep {
			return
		}
		old = toolIdx[:len(toolIdx)-keep]
	} else {
		old = toolIdx
	}
	for _, idx := range old {
		messages[idx].Content = Placeholder
	}
}

// SplitForCompact 严格在 user 消息边界将历史（约定 messages[0] 为 system）切分为 (旧历史, 最近轮次)。
func SplitForCompact(messages []llm.Message, keepTurns int) (old, recent []llm.Message, ok bool) {
	if keepTurns <= 0 {
		keepTurns = KeepLastTurns
	}
	var userIdx []int
	for i, m := range messages {
		if m.Role == "user" {
			userIdx = append(userIdx, i)
		}
	}
	if len(userIdx) <= keepTurns {
		return nil, nil, false
	}
	cut := userIdx[len(userIdx)-keepTurns]
	if cut <= 1 {
		return nil, nil, false
	}
	return messages[1:cut], messages[cut:], true
}

// RenderForSummary 将待压缩的历史消息拍平成纯文本。
func RenderForSummary(msgs []llm.Message) string {
	lines := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			calls := make([]string, 0, len(m.ToolCalls))
			for _, c := range m.ToolCalls {
				calls = append(calls, fmt.Sprintf("%s(%s)", c.Function.Name, c.Function.Arguments))
			}
			if m.Content != "" {
				lines = append(lines, fmt.Sprintf("[assistant] %s", m.Content))
			}
			lines = append(lines, fmt.Sprintf("[assistant tool_call] %s", strings.Join(calls, ", ")))
		} else {
			lines = append(lines, fmt.Sprintf("[%s] %s", m.Role, m.Content))
		}
	}
	return strings.Join(lines, "\n")
}

// Compact 调用模型浓缩旧轮次，保留 messages[0] 与最近 KeepLastTurns 轮完整对话。
func Compact(ctx context.Context, client llm.Client, model string, messages []llm.Message) ([]llm.Message, error) {
	old, recent, ok := SplitForCompact(messages, KeepLastTurns)
	if !ok {
		return messages, nil
	}

	resp, err := client.Chat(ctx, llm.ChatRequest{
		Model: model,
		Messages: []llm.Message{
			llm.SystemMessage(SummaryPrompt),
			llm.UserMessage(RenderForSummary(old)),
		},
	})
	if err != nil {
		return nil, err
	}

	summary := resp.Message.Content
	out := make([]llm.Message, 0, 3+len(recent))
	out = append(out,
		messages[0],
		llm.UserMessage("[上下文压缩摘要]\n"+summary),
		llm.AssistantMessage("已接收前序工作摘要，继续执行当前任务。"),
	)
	out = append(out, recent...)
	return out, nil
}

// CloneMessages 深拷贝消息切片及其 ToolCalls，用于出错回滚与并发快照隔离。
func CloneMessages(src []llm.Message) []llm.Message {
	if src == nil {
		return nil
	}
	dst := make([]llm.Message, len(src))
	for i, m := range src {
		dst[i] = m
		if len(m.ToolCalls) > 0 {
			dst[i].ToolCalls = make([]llm.ToolCall, len(m.ToolCalls))
			copy(dst[i].ToolCalls, m.ToolCalls)
		}
	}
	return dst
}

// SessionDir 返回位于 StateDir 下的会话存储目录。
func SessionDir(stateDir string) string {
	return filepath.Join(stateDir, "sessions")
}

// SaveSession 将会话消息以带缩进 JSON 原子写入 <stateDir>/sessions/<name>.json。
func SaveSession(stateDir, name string, messages []llm.Message) error {
	data, err := json.MarshalIndent(messages, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.AtomicWriteFile(filepath.Join(SessionDir(stateDir), name+".json"), data, 0o644)
}

// LoadSession 读取历史会话消息；文件不存在时返回 (nil, nil)。
func LoadSession(stateDir, name string) ([]llm.Message, error) {
	path := filepath.Join(SessionDir(stateDir), name+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var messages []llm.Message
	if err := json.Unmarshal(data, &messages); err != nil {
		return nil, err
	}
	return messages, nil
}

// SessionInfo 描述磁盘上已保存的一个会话摘要。
type SessionInfo struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	MessageCount int    `json:"message_count"`
	UpdatedAt    int64  `json:"updated_at"`
}

var validSessionIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// ValidSessionID 校验会话 ID 是否仅包含安全字符（防路径穿越）。
func ValidSessionID(id string) bool {
	return validSessionIDRe.MatchString(id)
}

// ListSessions 扫描会话目录并按最近修改时间降序返回会话摘要列表。
func ListSessions(stateDir string) ([]SessionInfo, error) {
	dir := SessionDir(stateDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []SessionInfo{}, nil
		}
		return nil, err
	}
	list := make([]SessionInfo, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if !ValidSessionID(id) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var msgs []llm.Message
		if err := json.Unmarshal(data, &msgs); err != nil {
			continue
		}
		title := id
		for _, m := range msgs {
			if m.Role == "user" && strings.TrimSpace(m.Content) != "" {
				firstLine := strings.SplitN(strings.TrimSpace(m.Content), "\n", 2)[0]
				title = fsutil.TruncateRunes(firstLine, 36)
				break
			}
		}
		list = append(list, SessionInfo{
			ID:           id,
			Title:        title,
			MessageCount: len(msgs),
			UpdatedAt:    info.ModTime().Unix(),
		})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].UpdatedAt != list[j].UpdatedAt {
			return list[i].UpdatedAt > list[j].UpdatedAt
		}
		return list[i].ID < list[j].ID
	})
	return list, nil
}

// RemoveSession 删除指定会话 JSON 文件（不存在时忽略错误）。
func RemoveSession(stateDir, name string) error {
	err := os.Remove(filepath.Join(SessionDir(stateDir), name+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
