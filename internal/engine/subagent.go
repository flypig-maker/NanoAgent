// 子 Agent 隔离编排与并行只读调查。
package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"nanoagent/internal/fsutil"
	"nanoagent/internal/policy"
)

const (
	MaxDepth    = 1
	SubMaxSteps = 15
	MaxParallel = 3
	ResultLimit = 3000
)

// NeverForSub 列出禁止暴露给子 Agent 的高权工具。
var NeverForSub = map[string]bool{
	"delegate":          true,
	"delegate_parallel": true,
	"schedule_task":     true,
	"cancel_task":       true,
	"list_tasks":        true,
	"submit_plan":       true,
	"remember":          true,
}

// SubSystem 是子 Agent 专用的独立系统提示词。
const SubSystem = "你是 NanoAgent 派生的子执行器，拥有独立上下文，看不到父会话历史。请仅依据下方任务说明行动，完成后返回简洁结论与关键依据，勿粘贴大段原文；无法完成时直接说明阻塞原因。"

// SubagentToolset 按角色计算子 Agent 允许使用的工具集合（explore 仅只读，worker 排除 NeverForSub）。
func (e *Engine) SubagentToolset(kind string) map[string]bool {
	out := make(map[string]bool)
	for _, name := range e.Registry.Names() {
		if NeverForSub[name] {
			continue
		}
		if kind == "explore" && e.ToolRisk(name) != policy.RiskSafe {
			continue
		}
		out[name] = true
	}
	return out
}

func (e *Engine) currentForSubagent(ctx context.Context) (*runContext, error) {
	rc := runContextFrom(ctx)
	if rc == nil || rc.Session == nil {
		return nil, fmt.Errorf("仅在 Agent 运行时可用")
	}
	if rc.Session.Depth >= MaxDepth {
		return nil, fmt.Errorf("子 Agent 不可继续派生下级子 Agent")
	}
	return rc, nil
}

func (e *Engine) spawnSubagent(ctx context.Context, task, kind string, rc *runContext, idx int) string {
	tag := "子Agent"
	if idx > 0 {
		tag = fmt.Sprintf("子Agent%d", idx)
	}

	sub := e.NewSession(fmt.Sprintf("%s/%s", rc.Session.Name, tag), SessionOptions{
		Ask:     rc.Session.Perms.Ask(),
		Persist: false,
		Tools:   e.SubagentToolset(kind),
		System:  SubSystem,
		Depth:   rc.Session.Depth + 1,
	})
	sub.Perms.SetMode(rc.Session.Perms.Mode())

	parentLog := rc.Log
	subLog := func(m string) {
		if parentLog != nil {
			parentLog(fmt.Sprintf("  [%s] %s", tag, m))
		}
	}

	res, err := e.Run(ctx, sub, task, rc.Client, WithModel(rc.Model), WithLog(subLog), WithMaxSteps(SubMaxSteps))
	if err != nil {
		return fmt.Sprintf("[%s 出错] %s", tag, err.Error())
	}

	if fsutil.RuneLen(res) > ResultLimit {
		res = fsutil.TruncateRunes(res, ResultLimit) + "\n...（结论过长，已截断）"
	}
	return fmt.Sprintf("[%s 结论]\n%s", tag, res)
}

func (e *Engine) registerSubagentTools() {
	e.Registry.Register(
		"delegate",
		"将边界清晰的子任务委派给独立子 Agent。kind=explore 仅只读调查，kind=worker 可写文件/跑命令（仍需用户确认）。task 中需写明目标与期望输出。",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task": map[string]any{"type": "string", "description": "完整子任务说明"},
				"kind": map[string]any{"type": "string", "enum": []string{"explore", "worker"}},
			},
			"required": []string{"task"},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			rc, err := e.currentForSubagent(ctx)
			if err != nil {
				return "Error: " + err.Error(), nil
			}
			task := fsutil.ArgString(args, "task")
			kind := fsutil.ArgStringDefault(args, "kind", "explore")
			return e.spawnSubagent(ctx, task, kind, rc, 0), nil
		},
	)

	e.Registry.Register(
		"delegate_parallel",
		fmt.Sprintf("并行派出最多 %d 个只读子 Agent 执行互不依赖的调查任务，汇总返回结论。", MaxParallel),
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tasks": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "string"},
				},
			},
			"required": []string{"tasks"},
		},
		func(ctx context.Context, args map[string]any) (string, error) {
			rc, err := e.currentForSubagent(ctx)
			if err != nil {
				return "Error: " + err.Error(), nil
			}
			rawTasks, ok := args["tasks"].([]any)
			if !ok {
				if strTasks, ok2 := args["tasks"].([]string); ok2 {
					rawTasks = make([]any, len(strTasks))
					for i, s := range strTasks {
						rawTasks[i] = s
					}
				}
			}
			if len(rawTasks) == 0 {
				return "Error: tasks 不能为空", nil
			}
			if len(rawTasks) > MaxParallel {
				return fmt.Sprintf("Error: 单次最多并行 %d 个子 Agent，当前传入 %d 个", MaxParallel, len(rawTasks)), nil
			}
			results := make([]string, len(rawTasks))
			var wg sync.WaitGroup
			for i, item := range rawTasks {
				i := i
				task := fmt.Sprint(item)
				wg.Add(1)
				go func() {
					defer wg.Done()
					results[i] = e.spawnSubagent(ctx, task, "explore", rc, i+1)
				}()
			}
			wg.Wait()
			return strings.Join(results, "\n\n"), nil
		},
	)
}
