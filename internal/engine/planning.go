// 待办清单（update_plan）与由代码强制只读的计划模式（/plan + submit_plan）。
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"nanoagent/internal/tool"
)

const (
	PlanMark       = "[plan]"
	OldPlan        = "[plan] 旧版待办清单已由后续版本覆盖"
	PlanModePrefix = "[计划模式] 当前只允许只读调查（写入与执行命令会被拒绝）。整理好分步方案后，调用 submit_plan 提交给用户审批。\n目标："
)

var planStatusMarks = map[string]string{
	"pending":     "[ ]",
	"in_progress": "[→]",
	"completed":   "[x]",
}

// PlanStep 表示待办清单中的单个步骤。
type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

// RenderPlan 将步骤渲染为带状态标记的文本清单。
func RenderPlan(steps []PlanStep) string {
	lines := make([]string, 0, len(steps))
	for _, s := range steps {
		lines = append(lines, fmt.Sprintf("%s %s", planStatusMarks[s.Status], s.Step))
	}
	return strings.Join(lines, "\n")
}

// EnterPlanMode 将会话切换到只读计划模式并返回包装后的用户输入。
func EnterPlanMode(session *Session, task string) string {
	session.Perms.SetMode("plan")
	return PlanModePrefix + task
}

// UpdatePlan 校验并更新 session.Plan，同时折叠历史中旧的 [plan] 工具输出。
func UpdatePlan(session *Session, steps []PlanStep) string {
	if len(steps) == 0 {
		return "Error: steps 不能为空"
	}
	inProgress := 0
	done := 0
	for _, s := range steps {
		if _, ok := planStatusMarks[s.Status]; !ok || s.Step == "" {
			return fmt.Sprintf("Error: 步骤格式无效：%+v，status 仅支持 pending/in_progress/completed", s)
		}
		if s.Status == "in_progress" {
			inProgress++
		}
		if s.Status == "completed" {
			done++
		}
	}
	if inProgress > 1 {
		return "Error: 同一时间最多允许一个步骤处于 in_progress"
	}

	copied := make([]PlanStep, len(steps))
	copy(copied, steps)
	session.Plan = copied

	for i := range session.Messages {
		if session.Messages[i].Role == "tool" && strings.HasPrefix(session.Messages[i].Content, PlanMark) {
			session.Messages[i].Content = OldPlan
		}
	}

	return fmt.Sprintf("%s 当前计划（%d/%d 完成）\n%s", PlanMark, done, len(steps), RenderPlan(steps))
}

func parsePlanSteps(raw any) ([]PlanStep, error) {
	if raw == nil {
		return nil, fmt.Errorf("steps 不能为空")
	}
	if typed, ok := raw.([]PlanStep); ok {
		return typed, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var steps []PlanStep
	if err := json.Unmarshal(data, &steps); err != nil {
		return nil, err
	}
	return steps, nil
}

func (e *Engine) registerPlanningTools() {
	e.Registry.Register(
		"update_plan",
		"维护当前任务的分步待办清单。超过 3 步的任务开始前先规划，推进时传完整列表更新状态，同一时间最多一个 in_progress。",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"steps": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"step":   map[string]any{"type": "string"},
							"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed"}},
						},
						"required": []string{"step", "status"},
					},
				},
			},
			"required": []string{"steps"},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			rc := runContextFrom(ctx)
			if rc == nil || rc.Session == nil {
				return "", fmt.Errorf("仅在 Agent 运行时可用")
			}
			steps, err := parsePlanSteps(args["steps"])
			if err != nil {
				return "Error: " + err.Error(), nil
			}
			return UpdatePlan(rc.Session, steps), nil
		},
	)

	e.Registry.Register(
		"submit_plan",
		"计划模式下提交完整执行计划供用户审批；批准后解除只读限制。",
		tool.StringParams(map[string]string{"plan": "分步骤执行计划（涉及文件与验证方式）"}),
		func(ctx context.Context, args map[string]any) (string, error) {
			rc := runContextFrom(ctx)
			if rc == nil || rc.Session == nil {
				return "", fmt.Errorf("仅在 Agent 运行时可用")
			}
			if rc.Session.Perms.Mode() != "plan" {
				return "Error: 当前未处于计划模式，可直接执行", nil
			}
			rc.Session.Perms.SetMode("normal")
			return "计划已获批准，已切换回正常模式，请按计划执行。", nil
		},
	)
}
