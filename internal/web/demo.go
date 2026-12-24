// Web 调试端演示模式：免 API Key、不联网的脚本化假模型。
//
// 演示流程：list_dir -> write_file(sysinfo.go) -> run_shell(go run sysinfo.go) -> 汇总结果。
// 每一步均附带 reasoning_content，便于观察思考过程透传与工具调用链路。
package web

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"nanoagent/internal/llm"
)

type demoStep struct {
	thought string
	name    string
	args    map[string]any
}

var demoScript = []demoStep{
	{
		thought: "先检查当前工作区目录结构，确认是否存在同名文件。",
		name:    "list_dir",
		args:    map[string]any{"path": "."},
	},
	{
		thought: "创建一个输出 Go 运行环境信息的示例程序 sysinfo.go。",
		name:    "write_file",
		args: map[string]any{
			"path": "sysinfo.go",
			"content": `package main

import (
	"fmt"
	"runtime"
)

func main() {
	fmt.Println("NanoAgent Demo Check: ok")
	fmt.Printf("runtime: %s/%s %s\n", runtime.GOOS, runtime.GOARCH, runtime.Version())
}
`,
		},
	},
	{
		thought: "文件已写入，执行 go run sysinfo.go 验证输出是否正常。",
		name:    "run_shell",
		args:    map[string]any{"command": "go run sysinfo.go"},
	},
}

// DemoClient 实现 llm.Client 与 llm.StreamClient，用于 -demo 模式与端到端测试。
type DemoClient struct {
	Delay time.Duration
}

var _ llm.StreamClient = (*DemoClient)(nil)

// NewDemoClient 创建带指定步间延迟的演示模型客户端。
func NewDemoClient(delay time.Duration) *DemoClient {
	return &DemoClient{Delay: delay}
}

func lastUserIndex(messages []llm.Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return i
		}
	}
	return 0
}

// Chat 按当前轮次已执行的工具步骤返回下一步脚本化响应。
func (d *DemoClient) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	if d.Delay > 0 {
		timer := time.NewTimer(d.Delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return llm.ChatResponse{}, ctx.Err()
		}
	}

	messages := req.Messages
	start := lastUserIndex(messages)
	step := 0
	var toolMsgs []llm.Message
	hasDenied := false
	for _, m := range messages[start:] {
		if m.Role == "assistant" {
			step++
		} else if m.Role == "tool" {
			toolMsgs = append(toolMsgs, m)
			if strings.HasPrefix(m.Content, "[权限拒绝]") {
				hasDenied = true
			}
		}
	}

	var msg llm.Message
	if len(req.Tools) == 0 {
		msg = llm.Message{
			Role:    "assistant",
			Content: "（演示模式摘要）已在工作区创建并运行 sysinfo.go 完成环境检查。",
		}
	} else if step < len(demoScript) && !hasDenied {
		ds := demoScript[step]
		argBytes, _ := json.Marshal(ds.args)
		msg = llm.Message{
			Role:             "assistant",
			Content:          "",
			ReasoningContent: ds.thought,
			ToolCalls: []llm.ToolCall{{
				ID:   fmt.Sprintf("call_%d_%d", len(messages), step),
				Type: "function",
				Function: llm.FunctionCall{
					Name:      ds.name,
					Arguments: string(argBytes),
				},
			}},
		}
	} else if hasDenied {
		msg = llm.Message{
			Role:             "assistant",
			Content:          "操作已被拒绝，已停止当前步骤。如需调整方案请直接说明。",
			ReasoningContent: "权限策略拒绝了该工具调用，不再重试，向用户说明状态。",
		}
	} else {
		out := ""
		if len(toolMsgs) > 0 {
			out = strings.TrimSpace(toolMsgs[len(toolMsgs)-1].Content)
		}
		msg = llm.Message{
			Role:             "assistant",
			Content:          fmt.Sprintf("已完成 sysinfo.go 创建与验证，运行输出：\n\n%s", out),
			ReasoningContent: "命令已成功执行，无需继续调用工具，整理最终结果返回。",
		}
	}

	totalRunes := 0
	for _, m := range messages {
		totalRunes += utf8.RuneCountInString(m.Content)
	}
	promptTokens := 300 + totalRunes/2
	completionTokens := 60
	return llm.ChatResponse{
		Message: msg,
		Usage: llm.Usage{
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
		},
	}, nil
}

// ChatStream 在模拟模式下按小块 rune 流式发送 ReasoningContent 与 Content 增量。
func (d *DemoClient) ChatStream(ctx context.Context, req llm.ChatRequest, onDelta func(llm.StreamDelta)) (llm.ChatResponse, error) {
	resp, err := d.Chat(ctx, req)
	if err != nil {
		return llm.ChatResponse{}, err
	}
	if onDelta == nil || len(req.Tools) == 0 {
		return resp, nil
	}

	emitChunks := func(text string, isReasoning bool) error {
		runes := []rune(text)
		const chunkSize = 5
		for i := 0; i < len(runes); i += chunkSize {
			if d.Delay > 0 {
				t := time.NewTimer(25 * time.Millisecond)
				select {
				case <-t.C:
				case <-ctx.Done():
					t.Stop()
					return ctx.Err()
				}
			}
			end := i + chunkSize
			if end > len(runes) {
				end = len(runes)
			}
			part := string(runes[i:end])
			if isReasoning {
				onDelta(llm.StreamDelta{ReasoningContent: part})
			} else {
				onDelta(llm.StreamDelta{Content: part})
			}
		}
		return nil
	}

	if resp.Message.ReasoningContent != "" {
		if err := emitChunks(resp.Message.ReasoningContent, true); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	if resp.Message.Content != "" {
		if err := emitChunks(resp.Message.Content, false); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return resp, nil
}
