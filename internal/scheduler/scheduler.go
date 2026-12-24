// 定时任务与心跳调度器：最小间隔限制、不补跑、受控预授权、心跳静默。
package scheduler

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nanoagent/internal/fsutil"
	"nanoagent/internal/policy"
)

const (
	MinInterval     = 5 * time.Minute // 最小调度间隔，防止误配打爆额度
	MaxTasks        = 20
	HeartbeatOK     = "SILENT_OK" // 心跳巡检无异常时的静默标记
	taskTimeLayout  = "2006-01-02T15:04:05"
	HeartbeatPrompt = "这是一次定时巡检。请按以下规则执行检查；如果没有值得主动汇报的异常或变化，只回复 " + HeartbeatOK + "，不要输出其他内容。\n巡检内容："
)

// Preauthorizable 限定无人值守任务允许预授权的工具（禁止 run_shell）。
var Preauthorizable = map[string]bool{
	"fetch_url":  true,
	"write_file": true,
}

var (
	reEvery = regexp.MustCompile(`^every\s+(\d+)\s*([mh])$`)
	reDaily = regexp.MustCompile(`^daily\s+(\d{1,2}):(\d{2})$`)
)

// Task 描述一条持久化的定时任务或心跳任务。
type Task struct {
	ID      string   `json:"id"`
	Spec    string   `json:"spec"`
	Prompt  string   `json:"prompt"`
	ChatID  string   `json:"chat_id"`
	Allow   []string `json:"allow"`
	Kind    string   `json:"kind"` // "task" 或 "heartbeat"
	NextRun string   `json:"next_run"`
}

// NextRun 计算 after 之后的下一次触发时间，支持 "every 30m"、"every 2h"、"daily 09:00"。
func NextRun(spec string, after time.Time) (time.Time, error) {
	s := strings.ToLower(strings.TrimSpace(spec))

	if m := reEvery.FindStringSubmatch(s); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil || n <= 0 {
			return time.Time{}, fmt.Errorf("间隔不合法：%q", spec)
		}
		delta := time.Duration(n) * time.Minute
		if m[2] == "h" {
			delta = time.Duration(n) * time.Hour
		}
		if delta < MinInterval {
			return time.Time{}, fmt.Errorf("间隔不能小于 %s", MinInterval)
		}
		return after.Add(delta), nil
	}

	if m := reDaily.FindStringSubmatch(s); m != nil {
		h, _ := strconv.Atoi(m[1])
		mi, _ := strconv.Atoi(m[2])
		if h > 23 || mi > 59 {
			return time.Time{}, fmt.Errorf("时间不合法：%q", spec)
		}
		t := time.Date(after.Year(), after.Month(), after.Day(), h, mi, 0, 0, after.Location())
		if !t.After(after) {
			t = t.AddDate(0, 0, 1)
		}
		return t, nil
	}

	return time.Time{}, fmt.Errorf("无法解析时间规则：%q（示例：every 30m / every 2h / daily 09:00）", spec)
}

func randomHex6() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%06x", time.Now().UnixNano()&0xffffff)
}

// Scheduler 是并发安全的任务调度器，状态持久化到 tasks.json。
type Scheduler struct {
	mu    sync.Mutex
	path  string
	now   func() time.Time
	tasks []Task
}

// New 创建调度器并加载 path 中已有任务；now 为 nil 时使用 time.Now。
func New(path string, now func() time.Time) *Scheduler {
	if now == nil {
		now = time.Now
	}
	s := &Scheduler{
		path: path,
		now:  now,
	}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &s.tasks)
	}
	return s
}

func (s *Scheduler) saveLocked() error {
	data, err := json.MarshalIndent(s.tasks, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.AtomicWriteFile(s.path, data, 0o644)
}

// Tasks 返回所有任务的快照拷贝。
func (s *Scheduler) Tasks() []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Task, len(s.tasks))
	copy(out, s.tasks)
	return out
}

// Add 校验数量上限、预授权白名单与时间规则后原子写入新任务。
func (s *Scheduler) Add(spec, prompt, chatID string, allow []string, kind string) (Task, error) {
	if kind == "" {
		kind = "task"
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.tasks) >= MaxTasks {
		return Task{}, fmt.Errorf("最多 %d 个任务", MaxTasks)
	}

	seen := make(map[string]bool)
	var bad []string
	var cleanAllow []string
	for _, a := range allow {
		a = strings.TrimSpace(a)
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		if !Preauthorizable[a] {
			bad = append(bad, a)
		} else {
			cleanAllow = append(cleanAllow, a)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return Task{}, fmt.Errorf("以下工具不支持预授权：%s", strings.Join(bad, ", "))
	}
	sort.Strings(cleanAllow)
	if cleanAllow == nil {
		cleanAllow = []string{}
	}

	next, err := NextRun(spec, s.now())
	if err != nil {
		return Task{}, err
	}
	task := Task{
		ID:      randomHex6(),
		Spec:    spec,
		Prompt:  prompt,
		ChatID:  chatID,
		Allow:   cleanAllow,
		Kind:    kind,
		NextRun: next.Format(taskTimeLayout),
	}

	s.tasks = append(s.tasks, task)
	if err := s.saveLocked(); err != nil {
		return Task{}, err
	}
	return task, nil
}

// Remove 删除匹配 taskID 的任务（chatID 非空时校验归属）。
func (s *Scheduler) Remove(taskID, chatID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.tasks)
	kept := make([]Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		if t.ID == taskID && (chatID == "" || t.ChatID == chatID) {
			continue
		}
		kept = append(kept, t)
	}
	s.tasks = kept
	_ = s.saveLocked()
	return len(s.tasks) < before
}

// Due 返回所有 next_run <= now() 的到期任务。
func (s *Scheduler) Due() []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var due []Task
	for _, t := range s.tasks {
		nt, err := time.ParseInLocation(taskTimeLayout, t.NextRun, now.Location())
		if err != nil {
			continue
		}
		if !nt.After(now) {
			due = append(due, t)
		}
	}
	return due
}

// MarkStarted 从当前时间重新计算 next_run（停机错过不补跑，崩溃不无限重试）。
func (s *Scheduler) MarkStarted(task Task) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := NextRun(task.Spec, s.now())
	if err != nil {
		return
	}
	formatted := next.Format(taskTimeLayout)
	for i := range s.tasks {
		if s.tasks[i].ID == task.ID {
			s.tasks[i].NextRun = formatted
			break
		}
	}
	_ = s.saveLocked()
}

// MakeTaskAsk 为无人值守任务返回 AskFunc：仅放行预授权工具，其余一律拒绝。
func MakeTaskAsk(task Task) policy.AskFunc {
	allowed := make(map[string]bool, len(task.Allow))
	for _, a := range task.Allow {
		allowed[a] = true
	}
	return func(name string, args map[string]any) (string, string) {
		if allowed[name] {
			return "y", ""
		}
		return "n", "无人值守任务未预授权该操作"
	}
}

// TaskInput 构造定时任务触发时发给 Agent 的用户输入文本。
func TaskInput(task Task) string {
	head := fmt.Sprintf("[定时任务 %s · 无人值守模式，未预授权的有副作用操作会被拒绝]\n", task.ID)
	if task.Kind == "heartbeat" {
		return head + HeartbeatPrompt + task.Prompt
	}
	return head + task.Prompt
}

// FormatTasks 将任务列表格式化为可读文本。
func FormatTasks(tasks []Task) string {
	if len(tasks) == 0 {
		return "当前没有定时任务。"
	}
	lines := make([]string, 0, len(tasks))
	for _, t := range tasks {
		kindTag := ""
		if t.Kind == "heartbeat" {
			kindTag = "[心跳] "
		}
		allowStr := ""
		if len(t.Allow) > 0 {
			allowStr = "  预授权：" + strings.Join(t.Allow, ",")
		}
		lines = append(lines, fmt.Sprintf("%s  %s  下次 %s  %s%s%s",
			t.ID, t.Spec, t.NextRun, kindTag, fsutil.TruncateRunes(t.Prompt, 40), allowStr))
	}
	return strings.Join(lines, "\n")
}
