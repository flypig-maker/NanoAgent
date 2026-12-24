// 内置工作区与网络基础工具：list_dir / read_file / edit_file / write_file / grep_search / find_files / run_shell / fetch_url。
package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"nanoagent/internal/fsutil"
)

const (
	DefaultReadMaxLines = 300
	maxGrepResults      = 100
	maxFindResults      = 200
	maxSearchFileSize   = 2 * 1024 * 1024
	maxGrepLineRunes    = 200
)

var skippedDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	".idea":        true,
}

func argInt(args map[string]any, key string, def int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return parsed
		}
	}
	return def
}

func argBool(args map[string]any, key string, def bool) bool {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}

func isBinaryBytes(data []byte) bool {
	check := data
	if len(check) > 8192 {
		check = check[:8192]
	}
	return bytes.IndexByte(check, 0) >= 0
}

func splitLinesNormalized(content string) []string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(content, "\n")
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// RegisterBuiltins 将内置工具注册到 reg，并绑定工作区路径边界。
func RegisterBuiltins(reg *Registry, workspace string) {
	if resolved, err := fsutil.EvalPath(workspace); err == nil {
		workspace = resolved
	}
	reg.Register(
		"list_dir",
		"列出工作区内指定目录的文件与子目录（目录末尾带 /）。",
		StringParams(map[string]string{"path": "目录路径，根目录传入 ."}),
		func(ctx context.Context, args map[string]any) (string, error) {
			pathStr := fsutil.ArgStringDefault(args, "path", ".")
			p, ok := fsutil.ResolveInWorkspace(workspace, pathStr)
			if !ok {
				return "[错误] 目标路径超出工作区边界", nil
			}
			entries, err := os.ReadDir(p)
			if err != nil {
				return "", err
			}
			if len(entries) == 0 {
				return "(空目录)", nil
			}
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				names = append(names, name)
			}
			sort.Strings(names)
			return strings.Join(names, "\n"), nil
		},
	)

	reg.Register(
		"read_file",
		fmt.Sprintf("读取工作区内文本文件。小文件直接返回原文；超过 %d 行自动按行号分页，也可用 start_line / end_line（1-based，含边界）指定区间。", DefaultReadMaxLines),
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":       map[string]any{"type": "string", "description": "文件路径"},
				"start_line": map[string]any{"type": "integer", "description": "起始行号（1-based，可选）"},
				"end_line":   map[string]any{"type": "integer", "description": "结束行号（1-based，含该行，可选）"},
			},
			"required": []string{"path"},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			pathStr := fsutil.ArgString(args, "path")
			p, ok := fsutil.ResolveInWorkspace(workspace, pathStr)
			if !ok {
				return "[错误] 目标路径超出工作区边界", nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			content := string(data)
			startLine := argInt(args, "start_line", 0)
			endLine := argInt(args, "end_line", 0)
			lines := splitLinesNormalized(content)
			total := len(lines)

			if startLine <= 0 && endLine <= 0 && total <= DefaultReadMaxLines {
				return content, nil
			}
			if total == 0 {
				return "", nil
			}
			start := startLine
			if start <= 0 {
				start = 1
			}
			if start > total {
				return fmt.Sprintf("Error: start_line=%d 超出文件总行数 %d", start, total), nil
			}
			end := endLine
			if end <= 0 || end > total {
				end = total
			}
			if end < start {
				return fmt.Sprintf("Error: end_line=%d 小于 start_line=%d", end, start), nil
			}
			if end-start+1 > DefaultReadMaxLines {
				end = start + DefaultReadMaxLines - 1
			}
			var b strings.Builder
			fmt.Fprintf(&b, "显示第 %d-%d 行（共 %d 行）:\n", start, end, total)
			for i := start; i <= end; i++ {
				fmt.Fprintf(&b, "%d: %s\n", i, lines[i-1])
			}
			return strings.TrimSuffix(b.String(), "\n"), nil
		},
	)

	reg.Register(
		"edit_file",
		"局部精确替换工作区文件内容（原子写入）。默认要求 old_text 在文件中唯一匹配；批量替换请设 replace_all=true。",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":        map[string]any{"type": "string", "description": "文件路径"},
				"old_text":    map[string]any{"type": "string", "description": "待替换的原文片段"},
				"new_text":    map[string]any{"type": "string", "description": "替换后的新文本（可为空字符串表示删除）"},
				"replace_all": map[string]any{"type": "boolean", "description": "是否替换全部匹配项，默认 false"},
			},
			"required": []string{"path", "old_text", "new_text"},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			pathStr := fsutil.ArgString(args, "path")
			oldText := fsutil.ArgString(args, "old_text")
			newText := fsutil.ArgString(args, "new_text")
			replaceAll := argBool(args, "replace_all", false)
			p, ok := fsutil.ResolveInWorkspace(workspace, pathStr)
			if !ok {
				return "[错误] 目标路径超出工作区边界", nil
			}
			if oldText == "" {
				return "Error: old_text 不能为空", nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			content := string(data)
			count := strings.Count(content, oldText)
			if count == 0 {
				return "Error: 未在文件中找到匹配的 old_text，请先调用 read_file 核对准确内容与缩进。", nil
			}
			if count > 1 && !replaceAll {
				return fmt.Sprintf("Error: old_text 匹配了 %d 处，请提供更多上下文使其唯一，或传 replace_all=true。", count), nil
			}
			replaced := strings.ReplaceAll(content, oldText, newText)
			mode := os.FileMode(0o644)
			if info, err := os.Stat(p); err == nil {
				mode = info.Mode().Perm()
			}
			if err := fsutil.AtomicWriteFile(p, []byte(replaced), mode); err != nil {
				return "", err
			}
			rel, err := filepath.Rel(workspace, p)
			if err != nil {
				rel = p
			}
			return fmt.Sprintf("已编辑 %s（替换 %d 处）", rel, count), nil
		},
	)

	reg.Register(
		"grep_search",
		"在工作区文本文件中搜索指定字面量或正则表达式，返回 文件:行号: 内容（自动跳过 .git / node_modules / vendor / .idea 与二进制文件）。",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":        map[string]any{"type": "string", "description": "搜索关键字或正则表达式"},
				"path":           map[string]any{"type": "string", "description": "限定目录或文件，默认 ."},
				"glob":           map[string]any{"type": "string", "description": "文件名通配过滤，如 *.go"},
				"is_regex":       map[string]any{"type": "boolean", "description": "是否按正则解析 pattern，默认 false"},
				"case_sensitive": map[string]any{"type": "boolean", "description": "是否区分大小写，默认 true"},
				"max_results":    map[string]any{"type": "integer", "description": "最大返回条数，默认 50，上限 100"},
			},
			"required": []string{"pattern"},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			pattern := fsutil.ArgString(args, "pattern")
			if pattern == "" {
				return "Error: pattern 不能为空", nil
			}
			pathStr := fsutil.ArgStringDefault(args, "path", ".")
			globPat := strings.TrimSpace(fsutil.ArgString(args, "glob"))
			isRegex := argBool(args, "is_regex", false)
			caseSensitive := argBool(args, "case_sensitive", true)
			maxRes := argInt(args, "max_results", 50)
			if maxRes <= 0 {
				maxRes = 50
			}
			if maxRes > maxGrepResults {
				maxRes = maxGrepResults
			}

			root, ok := fsutil.ResolveInWorkspace(workspace, pathStr)
			if !ok {
				return "[错误] 目标路径超出工作区边界", nil
			}

			var re *regexp.Regexp
			if isRegex {
				expr := pattern
				if !caseSensitive {
					expr = "(?i)" + expr
				}
				var err error
				re, err = regexp.Compile(expr)
				if err != nil {
					return fmt.Sprintf("Error: 无效正则表达式：%v", err), nil
				}
			}
			needle := pattern
			if !caseSensitive {
				needle = strings.ToLower(pattern)
			}

			var matches []string
			truncated := false
			walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if d.IsDir() {
					if p != root && skippedDirs[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				if globPat != "" {
					if matched, _ := filepath.Match(globPat, d.Name()); !matched {
						return nil
					}
				}
				info, err := d.Info()
				if err != nil || info.Size() > maxSearchFileSize {
					return nil
				}
				data, err := os.ReadFile(p)
				if err != nil || isBinaryBytes(data) {
					return nil
				}
				rel, err := filepath.Rel(workspace, p)
				if err != nil {
					rel = p
				}
				rel = filepath.ToSlash(rel)
				lines := splitLinesNormalized(string(data))
				for i, line := range lines {
					hit := false
					if re != nil {
						hit = re.MatchString(line)
					} else if caseSensitive {
						hit = strings.Contains(line, needle)
					} else {
						hit = strings.Contains(strings.ToLower(line), needle)
					}
					if !hit {
						continue
					}
					trimmed := strings.TrimSpace(line)
					if fsutil.RuneLen(trimmed) > maxGrepLineRunes {
						trimmed = fsutil.TruncateRunes(trimmed, maxGrepLineRunes) + "..."
					}
					matches = append(matches, fmt.Sprintf("%s:%d: %s", rel, i+1, trimmed))
					if len(matches) >= maxRes {
						truncated = true
						return fs.SkipAll
					}
				}
				return nil
			})
			if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
				if errors.Is(walkErr, context.Canceled) {
					return "[已取消] 搜索已中止。", nil
				}
				return "", walkErr
			}
			if len(matches) == 0 {
				return "(无匹配结果)", nil
			}
			out := strings.Join(matches, "\n")
			if truncated {
				out += fmt.Sprintf("\n...（已达到上限 %d 条结果，请缩小 path 或 glob 范围）", maxRes)
			}
			return out, nil
		},
	)

	reg.Register(
		"find_files",
		"按文件名或路径通配符在工作区内查找文件（自动跳过 .git / node_modules / vendor / .idea）。",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":     map[string]any{"type": "string", "description": "通配符模式，如 *.go 或 **/*_test.go，默认 *"},
				"path":        map[string]any{"type": "string", "description": "起始目录，默认 ."},
				"max_results": map[string]any{"type": "integer", "description": "最大返回文件数，默认 100，上限 200"},
			},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			pat := strings.TrimSpace(fsutil.ArgStringDefault(args, "pattern", "*"))
			if pat == "" {
				pat = "*"
			}
			patClean := strings.TrimPrefix(filepath.ToSlash(pat), "**/")
			pathStr := fsutil.ArgStringDefault(args, "path", ".")
			maxRes := argInt(args, "max_results", 100)
			if maxRes <= 0 {
				maxRes = 100
			}
			if maxRes > maxFindResults {
				maxRes = maxFindResults
			}

			root, ok := fsutil.ResolveInWorkspace(workspace, pathStr)
			if !ok {
				return "[错误] 目标路径超出工作区边界", nil
			}

			var found []string
			walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if d.IsDir() {
					if p != root && skippedDirs[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				rel, err := filepath.Rel(workspace, p)
				if err != nil {
					rel = p
				}
				rel = filepath.ToSlash(rel)
				okBase, _ := filepath.Match(patClean, d.Name())
				okRel := false
				if !okBase {
					okRel, _ = filepath.Match(patClean, rel)
				}
				if okBase || okRel {
					found = append(found, rel)
				}
				return nil
			})
			if walkErr != nil {
				if errors.Is(walkErr, context.Canceled) {
					return "[已取消] 查找已中止。", nil
				}
				return "", walkErr
			}
			if len(found) == 0 {
				return "(未找到匹配文件)", nil
			}
			sort.Strings(found)
			truncated := false
			if len(found) > maxRes {
				found = found[:maxRes]
				truncated = true
			}
			out := strings.Join(found, "\n")
			if truncated {
				out += fmt.Sprintf("\n...（已截断，仅显示前 %d 个文件）", maxRes)
			}
			return out, nil
		},
	)

	reg.Register(
		"write_file",
		"写入工作区内文件（自动创建缺失目录，已存在则覆盖）。",
		StringParams(map[string]string{"path": "文件路径", "content": "完整文件内容"}),
		func(ctx context.Context, args map[string]any) (string, error) {
			pathStr := fsutil.ArgString(args, "path")
			content := fsutil.ArgString(args, "content")
			p, ok := fsutil.ResolveInWorkspace(workspace, pathStr)
			if !ok {
				return "[错误] 目标路径超出工作区边界", nil
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				return "", err
			}
			rel, err := filepath.Rel(workspace, p)
			if err != nil {
				rel = p
			}
			return fmt.Sprintf("已写入 %s（%d 字符）", rel, fsutil.RuneLen(content)), nil
		},
	)

	reg.Register(
		"run_shell",
		"在工作区根目录执行一条 shell 命令（超时 30 秒）。",
		StringParams(map[string]string{"command": "待执行的 shell 命令"}),
		func(ctx context.Context, args map[string]any) (string, error) {
			cmdStr := fsutil.ArgString(args, "command")
			timeout := 30 * time.Second
			cmdCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			cmd := exec.CommandContext(cmdCtx, "sh", "-c", cmdStr)
			cmd.Dir = workspace
			configureShellProcess(cmd)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			if errors.Is(ctx.Err(), context.Canceled) {
				return "[已取消] 任务被中止，命令已终止。", nil
			}
			if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
				return fmt.Sprintf("[超时] 命令执行超过 %d 秒，已终止。", int(timeout.Seconds())), nil
			}
			exitCode := 0
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					exitCode = exitErr.ExitCode()
				} else {
					return "", err
				}
			}
			return fmt.Sprintf("[exit %d]\n%s%s", exitCode, stdout.String(), stderr.String()), nil
		},
	)

	reg.Register(
		"fetch_url",
		"读取指定 http/https URL 的文本响应（超时 15 秒）。",
		StringParams(map[string]string{"url": "完整 URL"}),
		func(ctx context.Context, args map[string]any) (string, error) {
			rawURL := strings.TrimSpace(fsutil.ArgString(args, "url"))
			if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
				return "", fmt.Errorf("url 必须以 http:// 或 https:// 开头：%q", rawURL)
			}
			reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()

			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
			if err != nil {
				return "", err
			}
			req.Header.Set("User-Agent", "NanoAgent")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return "", err
			}
			defer resp.Body.Close()

			data, err := io.ReadAll(resp.Body)
			if err != nil {
				return "", err
			}
			return string(data), nil
		},
	)
}
