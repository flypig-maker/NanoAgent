// 项目说明（AGENTS.md 常驻）与技能目录（SKILL.md 按需加载）。
package skill

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"nanoagent/internal/fsutil"
)

const (
	Mark          = "[skill]" // 配合 memory.KeepPrefixes，防止技能说明被上下文折叠
	MaxNotesChars = 3000      // AGENTS.md 注入上限（按 rune 计）
)

// Info 描述在 <workspace>/skills/*/SKILL.md 中发现的一个技能。
type Info struct {
	Name        string
	Description string
	Path        string
}

// Parse 将 SKILL.md 拆分为 frontmatter 元数据与正文。
func Parse(text string) (map[string]string, string) {
	trimmed := strings.TrimSpace(text)
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return map[string]string{}, trimmed
	}
	meta := make(map[string]string)
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			body := strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
			return meta, body
		}
		if key, val, ok := strings.Cut(lines[i], ":"); ok {
			meta[strings.TrimSpace(key)] = strings.TrimSpace(val)
		}
	}
	return map[string]string{}, trimmed
}

// Discover 扫描 skillsDir/*/SKILL.md，跳过缺少 description 的无效技能。
func Discover(skillsDir string, log func(string)) map[string]Info {
	found := make(map[string]Info)
	matches, err := filepath.Glob(filepath.Join(skillsDir, "*", "SKILL.md"))
	if err != nil {
		return found
	}
	sort.Strings(matches)
	for _, f := range matches {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		meta, _ := Parse(string(data))
		name := meta["name"]
		if name == "" {
			name = filepath.Base(filepath.Dir(f))
		}
		if meta["description"] == "" {
			if log != nil {
				log(fmt.Sprintf("[skills] 跳过 %s：缺少 description", f))
			}
			continue
		}
		found[name] = Info{
			Name:        name,
			Description: meta["description"],
			Path:        f,
		}
	}
	return found
}

// RenderIndex 生成注入 System Prompt 的排序技能索引（仅含名称与用途摘要）。
func RenderIndex(workspace string, log func(string)) string {
	found := Discover(filepath.Join(workspace, "skills"), log)
	if len(found) == 0 {
		return ""
	}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	lines := []string{
		"",
		"## 可用技能",
		"以下为技能索引。遇到匹配任务时，请先调用 load_skill 读取完整规范后再执行。",
	}
	for _, n := range names {
		lines = append(lines, fmt.Sprintf("- %s：%s", n, found[n].Description))
	}
	return strings.Join(lines, "\n")
}

// LoadProjectNotes 读取工作区根目录 AGENTS.md 并截断至 MaxNotesChars。
func LoadProjectNotes(workspace string) string {
	p := filepath.Join(workspace, "AGENTS.md")
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	text := fsutil.TruncateRunes(string(data), MaxNotesChars)
	return "\n\n## 工作区说明（AGENTS.md）\n" + text
}

// LoadBody 按需读取指定技能的 SKILL.md 正文及同级附加资源清单，返回带 Mark 前缀的文本。
func LoadBody(workspace, name string, log func(string)) string {
	skillsDir := filepath.Join(workspace, "skills")
	found := Discover(skillsDir, log)
	info, ok := found[name]
	if !ok {
		names := make([]string, 0, len(found))
		for n := range found {
			names = append(names, n)
		}
		sort.Strings(names)
		avail := "无"
		if len(names) > 0 {
			avail = strings.Join(names, ", ")
		}
		return fmt.Sprintf("Error: 未找到技能 %q，可用：%s", name, avail)
	}

	data, err := os.ReadFile(info.Path)
	if err != nil {
		return fmt.Sprintf("Error: %s", err.Error())
	}
	_, body := Parse(string(data))

	dir := filepath.Dir(info.Path)
	entries, _ := os.ReadDir(dir)
	var extras []string
	for _, e := range entries {
		if e.Name() != "SKILL.md" {
			extras = append(extras, e.Name())
		}
	}
	sort.Strings(extras)
	note := ""
	if len(extras) > 0 {
		rel, err := filepath.Rel(workspace, dir)
		if err != nil {
			rel = dir
		}
		note = fmt.Sprintf("\n\n（同目录 %s/ 附加文件：%s）", rel, strings.Join(extras, ", "))
	}

	return fmt.Sprintf("%s %s\n%s%s", Mark, name, body, note)
}
