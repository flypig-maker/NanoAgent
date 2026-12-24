// 并发安全的工具注册表与统一执行器。
package tool

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"nanoagent/internal/fsutil"
	"nanoagent/internal/llm"
)

// MaxOutput 限制单个工具返回结果的最大字符数（按 rune 计）。
const MaxOutput = 8000

// Func 是所有内置工具、技能工具与 MCP 工具的统一执行签名。
type Func func(ctx context.Context, args map[string]any) (string, error)

type registeredTool struct {
	schema llm.ToolSchema
	fn     Func
}

// Registry 维护工具定义与执行器，并固定注册顺序以保护服务端 Prompt Cache。
type Registry struct {
	mu    sync.RWMutex
	order []string
	tools map[string]registeredTool
}

// NewRegistry 创建一个空的工具注册表。
func NewRegistry() *Registry {
	return &Registry{
		tools: make(map[string]registeredTool),
	}
}

// Register 注册或覆盖一个工具的定义与执行函数。
func (r *Registry) Register(name, description string, parameters map[string]any, fn Func) {
	if parameters == nil {
		parameters = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[name]; !exists {
		r.order = append(r.order, name)
	}
	r.tools[name] = registeredTool{
		schema: llm.ToolSchema{
			Type: "function",
			Function: llm.FunctionSchema{
				Name:        name,
				Description: description,
				Parameters:  parameters,
			},
		},
		fn: fn,
	}
}

// Schemas 按注册顺序返回全部工具的 JSON Schema。
func (r *Registry) Schemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]llm.ToolSchema, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.tools[name].schema)
	}
	return out
}

// Names 按注册顺序返回全部已注册工具名。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

// Has 判断指定工具是否已注册。
func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.tools[name]
	return ok
}

// Execute 统一执行指定工具，将 error 与 panic 转为字符串返回，并对超长输出按 rune 截断。
func (r *Registry) Execute(ctx context.Context, name string, args map[string]any) (out string) {
	r.mu.RLock()
	t, ok := r.tools[name]
	var available []string
	if !ok {
		available = append([]string(nil), r.order...)
	}
	r.mu.RUnlock()

	if !ok {
		return fmt.Sprintf("Error: 未注册工具 '%s'，当前可用：%s", name, strings.Join(available, ", "))
	}

	defer func() {
		if rec := recover(); rec != nil {
			out = fmt.Sprintf("Error: panic: %v", rec)
		}
	}()

	res, err := t.fn(ctx, args)
	if err != nil {
		return fmt.Sprintf("Error: %s", err.Error())
	}

	if total := fsutil.RuneLen(res); total > MaxOutput {
		res = fsutil.TruncateRunes(res, MaxOutput) + fmt.Sprintf("\n...（输出已截断，共 %d 字符）", total)
	}
	return res
}

// StringParams 快速构建全必填字符串参数的 JSON Schema（键排序保证序列化稳定）。
func StringParams(props map[string]string) map[string]any {
	p := make(map[string]any, len(props))
	required := make([]string, 0, len(props))
	for k := range props {
		required = append(required, k)
	}
	sort.Strings(required)
	for _, k := range required {
		p[k] = map[string]any{
			"type":        "string",
			"description": props[k],
		}
	}
	return map[string]any{
		"type":       "object",
		"properties": p,
		"required":   required,
	}
}
