package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestBuiltinRegistry(t *testing.T) (*Registry, string) {
	t.Helper()
	ws := t.TempDir()
	reg := NewRegistry()
	RegisterBuiltins(reg, ws)
	return reg, ws
}

func TestReadFilePagination(t *testing.T) {
	reg, ws := newTestBuiltinRegistry(t)
	ctx := context.Background()

	smallPath := filepath.Join(ws, "small.txt")
	if err := os.WriteFile(smallPath, []byte("line1\nline2"), 0o644); err != nil {
		t.Fatalf("write small.txt: %v", err)
	}
	if got := reg.Execute(ctx, "read_file", map[string]any{"path": "small.txt"}); got != "line1\nline2" {
		t.Fatalf("expected raw small file, got %q", got)
	}

	gotRange := reg.Execute(ctx, "read_file", map[string]any{"path": "small.txt", "start_line": 2, "end_line": 2})
	if !strings.Contains(gotRange, "显示第 2-2 行（共 2 行）") || !strings.Contains(gotRange, "2: line2") {
		t.Fatalf("unexpected ranged read: %q", gotRange)
	}

	var b strings.Builder
	for i := 1; i <= 350; i++ {
		fmt.Fprintf(&b, "row-%d\n", i)
	}
	if err := os.WriteFile(filepath.Join(ws, "big.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write big.txt: %v", err)
	}
	gotBig := reg.Execute(ctx, "read_file", map[string]any{"path": "big.txt"})
	if !strings.Contains(gotBig, "显示第 1-300 行（共 350 行）") || strings.Contains(gotBig, "301: row-301") {
		t.Fatalf("expected big file auto-paged to 300 lines, got prefix %q", gotBig[:min(120, len(gotBig))])
	}
	gotTail := reg.Execute(ctx, "read_file", map[string]any{"path": "big.txt", "start_line": 301})
	if !strings.Contains(gotTail, "显示第 301-350 行（共 350 行）") || !strings.Contains(gotTail, "350: row-350") {
		t.Fatalf("unexpected tail read: %q", gotTail)
	}
}

func TestEditFileCases(t *testing.T) {
	reg, ws := newTestBuiltinRegistry(t)
	ctx := context.Background()
	fp := filepath.Join(ws, "code.go")
	if err := os.WriteFile(fp, []byte("a := 1\nb := 2\na := 1\n"), 0o644); err != nil {
		t.Fatalf("write code.go: %v", err)
	}

	// 未找到报错
	if got := reg.Execute(ctx, "edit_file", map[string]any{"path": "code.go", "old_text": "nope", "new_text": "x"}); !strings.HasPrefix(got, "Error:") {
		t.Fatalf("expected Error for missing old_text, got %q", got)
	}
	// 多重匹配拒绝
	if got := reg.Execute(ctx, "edit_file", map[string]any{"path": "code.go", "old_text": "a := 1", "new_text": "a := 9"}); !strings.Contains(got, "匹配了 2 处") {
		t.Fatalf("expected duplicate rejection, got %q", got)
	}
	// 唯一替换成功
	if got := reg.Execute(ctx, "edit_file", map[string]any{"path": "code.go", "old_text": "b := 2", "new_text": "b := 20"}); !strings.Contains(got, "替换 1 处") {
		t.Fatalf("expected single replace success, got %q", got)
	}
	// replace_all=true 批量替换
	if got := reg.Execute(ctx, "edit_file", map[string]any{"path": "code.go", "old_text": "a := 1", "new_text": "a := 9", "replace_all": true}); !strings.Contains(got, "替换 2 处") {
		t.Fatalf("expected replace_all success, got %q", got)
	}
	data, _ := os.ReadFile(fp)
	if string(data) != "a := 9\nb := 20\na := 9\n" {
		t.Fatalf("unexpected file content: %q", string(data))
	}
}

func TestGrepSearchAndFindFiles(t *testing.T) {
	reg, ws := newTestBuiltinRegistry(t)
	ctx := context.Background()

	mustWrite := func(rel string, content []byte) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, content, 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustWrite("pkg/app.go", []byte("package pkg\nfunc HelloWorld() {}\n"))
	mustWrite("pkg/notes.txt", []byte("hello world note\n"))
	mustWrite("pkg/bin.dat", []byte("hello\x00world"))
	mustWrite(".git/config", []byte("hello in git\n"))

	g1 := reg.Execute(ctx, "grep_search", map[string]any{"pattern": "HelloWorld", "glob": "*.go"})
	if !strings.Contains(g1, "pkg/app.go:2:") || strings.Contains(g1, "notes.txt") {
		t.Fatalf("unexpected grep literal result: %q", g1)
	}
	g2 := reg.Execute(ctx, "grep_search", map[string]any{"pattern": "hello\\s+world", "is_regex": true, "case_sensitive": false})
	if !strings.Contains(g2, "pkg/notes.txt:1:") || strings.Contains(g2, "bin.dat") || strings.Contains(g2, ".git/config") {
		t.Fatalf("unexpected grep regex result: %q", g2)
	}

	f1 := reg.Execute(ctx, "find_files", map[string]any{"pattern": "**/*.go"})
	if f1 != "pkg/app.go" {
		t.Fatalf("unexpected find_files result: %q", f1)
	}
	f2 := reg.Execute(ctx, "find_files", map[string]any{"pattern": "*"})
	if strings.Contains(f2, ".git/") || !strings.Contains(f2, "pkg/notes.txt") {
		t.Fatalf("find_files should skip .git, got %q", f2)
	}
}

func TestRunShellRespectsCancel(t *testing.T) {
	reg, _ := newTestBuiltinRegistry(t)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan string, 1)
	start := time.Now()
	go func() {
		done <- reg.Execute(ctx, "run_shell", map[string]any{"command": "sleep 10"})
	}()

	time.Sleep(150 * time.Millisecond)
	cancel()

	select {
	case out := <-done:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("expected cancelled shell to terminate quickly, took %v", elapsed)
		}
		if !strings.Contains(out, "[已取消]") {
			t.Fatalf("expected cancelled message, got %q", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("run_shell did not terminate after context cancel")
	}
}
