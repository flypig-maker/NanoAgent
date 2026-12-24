// 纯标准库手写的最小 stdio MCP 服务器示例，用来配合测试 mcp_client.go。
//
// 提供两个只读工具：
// - now：返回当前本地时间；
// - word_count：按 Unicode 字符数和行数统计文本。
//
// 注意：stdio 模式下 stdout 专用于输出 JSON-RPC 2.0 响应，一切调试日志必须写到 stderr。
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

var demoTools = []map[string]any{
	{
		"name":        "now",
		"description": "返回当前的本地时间。",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	},
	{
		"name":        "word_count",
		"description": "统计一段文字的字符数和行数。",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
			},
			"required": []string{"text"},
		},
	},
}

// callTool 分发具体工具执行，返回值依次为 (输出文本, 是否为工具级错误 isError)。
func callTool(name string, args map[string]any) (string, bool) {
	switch name {
	case "now":
		return time.Now().Format("2006-01-02T15:04:05"), false
	case "word_count":
		text, _ := args["text"].(string)
		charCount := utf8.RuneCountInString(text)
		lines := 1
		if text != "" {
			// 忽略末尾单个换行符，避免把结尾空行多算一行。
			lines = len(strings.Split(strings.TrimSuffix(text, "\n"), "\n"))
		}
		return fmt.Sprintf("%d 个字符，%d 行", charCount, lines), false
	default:
		// 工具不存在时返回 isError=true，客户端会据此加上 "Error: " 前缀。
		return fmt.Sprintf("没有工具 %s", name), true
	}
}

// handle 处理 MCP 协议方法；返回 (_, false) 时上层回复 JSON-RPC -32601 Method not found。
func handle(method string, params map[string]any) (map[string]any, bool) {
	switch method {
	case "initialize":
		// 握手阶段回传协议版本、能力声明和服务器元信息。
		proto, _ := params["protocolVersion"].(string)
		if proto == "" {
			proto = "2025-11-25"
		}
		return map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "demo", "version": "1.0"},
		}, true
	case "tools/list":
		return map[string]any{"tools": demoTools}, true
	case "tools/call":
		name, _ := params["name"].(string)
		args, _ := params["arguments"].(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		text, isErr := callTool(name, args)
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isErr,
		}, true
	default:
		return nil, false
	}
}

func main() {
	// 1. 准备按行读取 stdin、按行写出 stdout（json.Encoder.Encode 会自动追加换行）的管道。
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(os.Stdout)

	// 2. 一行一条 JSON-RPC 2.0 消息循环处理。
	for scanner.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			continue
		}
		id, hasID := msg["id"]
		if !hasID || id == nil {
			// 没有 id 的消息是通知（如 notifications/initialized），规范要求不回复。
			continue
		}
		method, _ := msg["method"].(string)
		params, _ := msg["params"].(map[string]any)
		if params == nil {
			params = map[string]any{}
		}

		// 3. 分发方法并按 JSON-RPC 2.0 信封打包 result 或 -32601 error。
		result, ok := handle(method, params)
		var reply map[string]any
		if ok {
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  result,
			}
		} else {
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"error": map[string]any{
					"code":    -32601,
					"message": fmt.Sprintf("未知方法 %s", method),
				},
			}
		}
		_ = enc.Encode(reply)
		// 日志只能写 stderr，写到 stdout 会破坏 JSON-RPC 通信。
		fmt.Fprintf(os.Stderr, "[demo] 处理了 %s\n", method)
	}
}
