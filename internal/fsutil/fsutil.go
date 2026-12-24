// 路径安全校验、原子文件写入与 UTF-8 字符安全辅助函数。
package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// ExpandTilde 将路径开头的 "~" 或 "~/" 展开为当前用户主目录。
func ExpandTilde(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// EvalPath 对最深已存在的祖先目录执行 EvalSymlinks，再把尚未创建的后缀拼回去。
// 这样既支持校验尚未创建的新文件，也能消除 macOS /var -> /private/var 等软链接差异。
func EvalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)

	var tail []string
	cur := abs
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// IsRelativeTo 判断 target 是否等于或位于 base 目录之下（双方应已完成路径规范化）。
func IsRelativeTo(target, base string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// ResolveInWorkspace 展开 ~ 与符号链接后判断 pathStr 是否落在 workspace 内。
func ResolveInWorkspace(workspace, pathStr string) (string, bool) {
	ws, err := EvalPath(workspace)
	if err != nil {
		return "", false
	}
	expanded := ExpandTilde(pathStr)
	if !filepath.IsAbs(expanded) {
		expanded = filepath.Join(ws, expanded)
	}
	target, err := EvalPath(expanded)
	if err != nil {
		return "", false
	}
	if !IsRelativeTo(target, ws) {
		return "", false
	}
	return target, true
}

// AtomicWriteFile 先写入同目录 .tmp 临时文件再 Rename 原子替换，防止崩溃留下半截文件。
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// RuneLen 按 Unicode 字符数统计长度。
func RuneLen(s string) int {
	return utf8.RuneCountInString(s)
}

// TruncateRunes 按 Unicode 字符边界截断前 n 个字符，避免切断多字节中文。
func TruncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// ArgString 安全提取工具参数中的字符串值，缺失或为 nil 时返回空串。
func ArgString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// ArgStringDefault 与 ArgString 相同，但缺失或为 nil 时返回默认值 def。
func ArgStringDefault(args map[string]any, key, def string) string {
	if args == nil {
		return def
	}
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}
