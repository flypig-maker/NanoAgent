package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestSkill(t *testing.T, workspace, name, text string) string {
	t.Helper()
	dir := filepath.Join(workspace, "skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	return dir
}

func TestParse(t *testing.T) {
	meta, body := Parse("---\nname: a\ndescription: 做 A: 带冒号\n---\n正文")
	if meta["name"] != "a" || meta["description"] != "做 A: 带冒号" || body != "正文" {
		t.Fatalf("unexpected parse result: meta=%v body=%q", meta, body)
	}
	if m, _ := Parse("无 frontmatter"); len(m) != 0 {
		t.Fatalf("expected empty meta without frontmatter, got %v", m)
	}
	if m, _ := Parse("---\nname: a\n没闭合"); len(m) != 0 {
		t.Fatalf("expected empty meta for unclosed frontmatter, got %v", m)
	}
}

func TestDiscoverAndLoadBody(t *testing.T) {
	ws := t.TempDir()
	d := writeTestSkill(t, ws, "git-commit", "---\nname: git-commit\ndescription: 写提交信息\n---\n规则正文")
	writeTestSkill(t, ws, "broken", "---\nname: broken\n---\n没有描述")
	if err := os.WriteFile(filepath.Join(d, "template.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write template: %v", err)
	}

	found := Discover(filepath.Join(ws, "skills"), nil)
	if _, ok := found["git-commit"]; !ok {
		t.Fatalf("expected git-commit discovered")
	}
	if _, ok := found["broken"]; ok {
		t.Fatalf("expected broken skill skipped")
	}
	if !strings.Contains(RenderIndex(ws, nil), "git-commit：写提交信息") {
		t.Fatalf("expected skill listing in section, got %q", RenderIndex(ws, nil))
	}
	out := LoadBody(ws, "git-commit", nil)
	if !strings.HasPrefix(out, "[skill] git-commit") || !strings.Contains(out, "规则正文") || !strings.Contains(out, "template.txt") {
		t.Fatalf("unexpected LoadBody output: %q", out)
	}
	if !strings.HasPrefix(LoadBody(ws, "nope", nil), "Error") {
		t.Fatalf("expected Error for missing skill")
	}
}

func TestAgentsMDInProjectNotes(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("测试命令是 go test ./..."), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	if !strings.Contains(LoadProjectNotes(ws), "go test ./...") {
		t.Fatalf("expected AGENTS.md content in project notes")
	}
}
