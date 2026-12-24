package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanModeBlocksWritesUntilApproved(t *testing.T) {
	e := newTestEngine(t)
	c := newFakeClient(
		callStep(testToolCall("c1", "write_file", map[string]any{"path": "early.txt", "content": "x"})),
		callStep(testToolCall("c2", "submit_plan", map[string]any{"plan": "1. 创建 ok.txt"})),
		callStep(testToolCall("c3", "write_file", map[string]any{"path": "ok.txt", "content": "done"})),
		textStep("已完成"),
	)
	s := e.NewSession("p1", SessionOptions{
		Ask:     func(string, map[string]any) (string, string) { return "y", "" },
		Persist: false,
	})
	prompt := EnterPlanMode(s, "创建 ok.txt")
	if _, err := e.Run(context.Background(), s, prompt, c); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.Config.Workspace, "early.txt")); !os.IsNotExist(err) {
		t.Fatalf("early.txt must not be written while in plan mode")
	}
	data, err := os.ReadFile(filepath.Join(e.Config.Workspace, "ok.txt"))
	if err != nil || string(data) != "done" {
		t.Fatalf("expected ok.txt with 'done', got %q, %v", string(data), err)
	}
	if s.Perms.Mode() != "normal" {
		t.Fatalf("expected normal mode after plan approval, got %q", s.Perms.Mode())
	}
}

func TestRejectedPlanStaysInPlanMode(t *testing.T) {
	e := newTestEngine(t)
	c := newFakeClient(
		callStep(testToolCall("c1", "submit_plan", map[string]any{"plan": "删库"})),
		textStep("好的，我改计划"),
	)
	s := e.NewSession("p2", SessionOptions{
		Ask:     func(string, map[string]any) (string, string) { return "n", "别删库" },
		Persist: false,
	})
	if _, err := e.Run(context.Background(), s, EnterPlanMode(s, "清理"), c); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(s.Messages[3].Content, "别删库") || s.Perms.Mode() != "plan" {
		t.Fatalf("expected rejection reason and plan mode preserved, msg=%q mode=%q", s.Messages[3].Content, s.Perms.Mode())
	}
}

func TestUpdatePlanKeepsOnlyLatest(t *testing.T) {
	e := newTestEngine(t)
	steps1 := []map[string]any{
		{"step": "读代码", "status": "in_progress"},
		{"step": "改代码", "status": "pending"},
	}
	steps2 := []map[string]any{
		{"step": "读代码", "status": "completed"},
		{"step": "改代码", "status": "in_progress"},
	}
	c := newFakeClient(
		callStep(testToolCall("c1", "update_plan", map[string]any{"steps": steps1})),
		callStep(testToolCall("c2", "update_plan", map[string]any{"steps": steps2})),
		textStep("ok"),
	)
	s := e.NewSession("p3", SessionOptions{Persist: false})
	if _, err := e.Run(context.Background(), s, "做事", c); err != nil {
		t.Fatalf("run: %v", err)
	}
	var tools []string
	for _, m := range s.Messages {
		if m.Role == "tool" {
			tools = append(tools, m.Content)
		}
	}
	if tools[0] != OldPlan {
		t.Fatalf("expected first plan folded to OldPlan, got %q", tools[0])
	}
	if !strings.HasPrefix(tools[1], "[plan] 当前计划（1/2 完成）") || !strings.Contains(tools[1], "[→] 改代码") {
		t.Fatalf("unexpected latest plan output: %q", tools[1])
	}
	if len(s.Plan) != 2 || s.Plan[0].Status != "completed" || s.Plan[1].Status != "in_progress" {
		t.Fatalf("unexpected session.Plan: %+v", s.Plan)
	}
}

func TestUpdatePlanValidation(t *testing.T) {
	e := newTestEngine(t)
	s := e.NewSession("p4", SessionOptions{Persist: false})
	two := []PlanStep{{Step: "a", Status: "in_progress"}, {Step: "b", Status: "in_progress"}}
	if !strings.HasPrefix(UpdatePlan(s, two), "Error") {
		t.Fatalf("expected error for two in_progress steps")
	}
	if !strings.HasPrefix(UpdatePlan(s, []PlanStep{{Step: "a", Status: "done"}}), "Error") {
		t.Fatalf("expected error for invalid status")
	}
}

func TestSubagentInheritsPlanMode(t *testing.T) {
	e := newTestEngine(t)
	if e.SubagentToolset("worker")["submit_plan"] {
		t.Fatalf("worker subagent must not have submit_plan")
	}
	c := newFakeClient(
		callStep(testToolCall("p", "delegate", map[string]any{"task": "写文件", "kind": "worker"})),
		callStep(testToolCall("s", "write_file", map[string]any{"path": "sub-plan.txt", "content": "x"})),
		textStep("被拒了"),
		textStep("子 Agent 写不了"),
	)
	s := e.NewSession("p5", SessionOptions{
		Ask:     func(string, map[string]any) (string, string) { return "y", "" },
		Persist: false,
	})
	s.Perms.SetMode("plan")
	if _, err := e.Run(context.Background(), s, "试试", c); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.Config.Workspace, "sub-plan.txt")); !os.IsNotExist(err) {
		t.Fatalf("subagent must not bypass parent plan mode")
	}
}
