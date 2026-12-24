// 模型客户端防腐层（基于官方 github.com/openai/openai-go/v4 SDK）
//
// 设计原则：
//  1. 外部 SDK 的 Union 类型复杂且随主版本变化，因此只在当前文件内做协议转换；
//     业务层（internal/engine、internal/memory 等）统一使用扁平的 Message 结构，便于会话 JSON 存盘、原地清理和调试展示。
//  2. 兼容 Qwen 等支持思考模式的 OpenAI 兼容接口（reasoning_content 透传与回传）。
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/shared"
)

// DefaultBaseURL 默认指向 Qwen 的 OpenAI 兼容接口，也可通过 BASE_URL 环境变量覆盖。
const DefaultBaseURL = "https://dashscope.aliyuncs.com/compatible-mode/v1"

// Message 是 Agent 内部统一的对话消息模型，兼容 OpenAI Chat Completions JSON 格式。
// 注意：Content 故意不加 omitempty，确保 system/user/tool 消息始终带有 "content" 字段，
// 避免部分严格校验的服务端因缺少 content 返回 400。
type Message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"` // 思考模式原文，带工具调用的同轮对话中需原样回传
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`        // 模型发起的工具调用列表
	ToolCallID       string     `json:"tool_call_id,omitempty"`      // role=="tool" 时用于配对对应的 tool_call
}

// SystemMessage 构造系统提示词消息（约定始终放在 session.Messages[0]）。
func SystemMessage(content string) Message {
	return Message{Role: "system", Content: content}
}

// UserMessage 构造用户输入消息。
func UserMessage(content string) Message {
	return Message{Role: "user", Content: content}
}

// AssistantMessage 构造模型回复消息，可附带工具调用列表。
func AssistantMessage(content string, toolCalls ...ToolCall) Message {
	return Message{Role: "assistant", Content: content, ToolCalls: toolCalls}
}

// ToolMessage 构造工具执行结果消息，toolCallID 必须与上一条 assistant 消息中的 ID 一致。
func ToolMessage(toolCallID, content string) Message {
	return Message{Role: "tool", Content: content, ToolCallID: toolCallID}
}

// ToolCall 表示模型在一次回复中请求调用的一个工具。
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall 包含工具名以及模型生成的 JSON 字符串参数。
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolSchema 是发送给模型的工具定义外壳（目前仅使用 function 类型）。
type ToolSchema struct {
	Type     string         `json:"type"`
	Function FunctionSchema `json:"function"`
}

// FunctionSchema 描述单个工具的名称、用途说明和 JSON Schema 参数规范。
// Description 本质上也是 Prompt 的一部分，直接影响模型何时及如何调用该工具。
type FunctionSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ChatRequest 封装一次模型调用的入参。
type ChatRequest struct {
	Model    string       `json:"model"`
	Messages []Message    `json:"messages"`
	Tools    []ToolSchema `json:"tools,omitempty"` // 为空时不传 tools（如摘要压缩请求）
}

// Usage 记录 API 返回的真实 token 消耗，用于判断是否触发上下文清理或压缩。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatResponse 封装模型返回的消息与 token 统计。
type ChatResponse struct {
	Message Message
	Usage   Usage
}

// StreamDelta 表示流式响应中的单个文本增量（思考过程或正文）。
type StreamDelta struct {
	Content          string
	ReasoningContent string
}

// Client 抽象模型调用接口，方便单元测试注入假模型、Web 端注入 TracingClient 包装器。
type Client interface {
	Chat(ctx context.Context, req ChatRequest) (ChatResponse, error)
}

// StreamClient 是可选的流式模型调用接口，支持边生成边回调增量。
type StreamClient interface {
	Client
	ChatStream(ctx context.Context, req ChatRequest, onDelta func(StreamDelta)) (ChatResponse, error)
}

var _ StreamClient = (*OpenAIClient)(nil)

// OpenAIClient 基于官方 github.com/openai/openai-go/v4 实现 Client 接口。
type OpenAIClient struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client // 允许测试或调用方替换底层 HTTP 客户端（例如注入 TLS 测试客户端）

	client openai.Client
}

// NewOpenAIClient 创建一个基于 openai-go/v4 的 OpenAI 兼容客户端。
// baseURL 为空时默认使用 DefaultBaseURL。
func NewOpenAIClient(apiKey, baseURL string) *OpenAIClient {
	// 1. 规范化接口地址：空值回落到阿里云百炼（DashScope）兼容接口，去掉末尾斜杠避免拼接路径时出现双斜杠。
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	// 2. 创建带 120s 超时的 HTTP 客户端，避免模型响应卡死导致整个 Agent 永久阻塞。
	hc := &http.Client{
		Timeout: 120 * time.Second,
		//Transport: &headerTransport{
		//	headers: map[string]string{
		//		"Authorization": "Bearer " + apiKey,
		//	},
		//	printCurl: true,
		//},
	}

	// 3. 初始化官方 openai-go/v4 客户端实例。
	client := openai.NewClient(
		option.WithAPIKey(apiKey),
		option.WithBaseURL(baseURL),
		option.WithHTTPClient(hc),
		option.WithHeader("Authorization", "Bearer "+apiKey),
		option.WithDebugLog(nil),
	)
	return &OpenAIClient{
		APIKey:     apiKey,
		BaseURL:    baseURL,
		HTTPClient: hc,
		client:     client,
	}
}

// toSDKMessages 将内部扁平 Message 切片转换为 SDK 的联合参数类型。
func toSDKMessages(msgs []Message) []openai.ChatCompletionMessageParamUnion {
	// 预分配容量，避免每追加一条消息就触发切片扩容。
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(msgs))
	for _, m := range msgs {
		// 按消息角色映射到 SDK 联合体中对应的指针分支（每次只填一个分支）。
		switch m.Role {
		case "system":
			out = append(out, openai.ChatCompletionMessageParamUnion{
				OfSystem: &openai.ChatCompletionSystemMessageParam{
					Content: openai.ChatCompletionSystemMessageParamContentUnion{
						OfString: openai.String(m.Content),
					},
				},
			})
		case "user":
			out = append(out, openai.ChatCompletionMessageParamUnion{
				OfUser: &openai.ChatCompletionUserMessageParam{
					Content: openai.ChatCompletionUserMessageParamContentUnion{
						OfString: openai.String(m.Content),
					},
				},
			})
		case "tool":
			// tool 消息必须带上对应的 ToolCallID，否则服务端无法把它和 assistant 的调用请求配对。
			out = append(out, openai.ChatCompletionMessageParamUnion{
				OfTool: &openai.ChatCompletionToolMessageParam{
					ToolCallID: m.ToolCallID,
					Content: openai.ChatCompletionToolMessageParamContentUnion{
						OfString: openai.String(m.Content),
					},
				},
			})
		case "assistant":
			asst := &openai.ChatCompletionAssistantMessageParam{}
			// 当存在 tool_calls 且正文为空时省略 content，符合 OpenAI 协议对工具调用消息的习惯。
			if m.Content != "" || len(m.ToolCalls) == 0 {
				asst.Content = openai.ChatCompletionAssistantMessageParamContentUnion{
					OfString: openai.String(m.Content),
				}
			}
			// 转换模型发起的所有 tool_calls（v4 中需包在 OfFunction 分支里）。
			if len(m.ToolCalls) > 0 {
				calls := make([]openai.ChatCompletionMessageToolCallUnionParam, 0, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					calls = append(calls, openai.ChatCompletionMessageToolCallUnionParam{
						OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
							ID: tc.ID,
							Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
								Name:      tc.Function.Name,
								Arguments: tc.Function.Arguments,
							},
						},
					})
				}
				asst.ToolCalls = calls
			}
			// 官方 Schema 不含 reasoning_content，需通过 SetExtraFields 原样附加回传给思考模型。
			if m.ReasoningContent != "" {
				asst.SetExtraFields(map[string]any{
					"reasoning_content": m.ReasoningContent,
				})
			}
			out = append(out, openai.ChatCompletionMessageParamUnion{OfAssistant: asst})
		default:
			// 遇到未知角色时兜底按 user 消息发送，防止静默丢弃历史。
			out = append(out, openai.ChatCompletionMessageParamUnion{
				OfUser: &openai.ChatCompletionUserMessageParam{
					Content: openai.ChatCompletionUserMessageParamContentUnion{
						OfString: openai.String(m.Content),
					},
				},
			})
		}
	}
	return out
}

// toSDKTools 将内部工具定义列表转换为 SDK v4 要求的联合类型切片。
func toSDKTools(tools []ToolSchema) []openai.ChatCompletionToolUnionParam {
	if len(tools) == 0 {
		return nil
	}
	out := make([]openai.ChatCompletionToolUnionParam, 0, len(tools))
	for _, t := range tools {
		fn := shared.FunctionDefinitionParam{
			Name: t.Function.Name,
		}
		// 仅在非空时设置 Description/Parameters，避免向 API 发出多余的零值字段。
		if t.Function.Description != "" {
			fn.Description = openai.String(t.Function.Description)
		}
		if t.Function.Parameters != nil {
			fn.Parameters = shared.FunctionParameters(t.Function.Parameters)
		}
		// 使用 SDK v4 提供的工厂函数包装为 function 类型的联合工具定义。
		out = append(out, openai.ChatCompletionFunctionTool(fn))
	}
	return out
}

// Chat 通过官方 openai-go/v4 SDK 发送一次 Chat Completions 请求，
// 并将响应统一转换回内部 ChatResponse（含 reasoning_content 提取）。
func (c *OpenAIClient) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	// 1. 组装 SDK 请求参数：模型名、消息列表、可选的工具清单。
	params := openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(req.Model),
		Messages: toSDKMessages(req.Messages),
	}
	if len(req.Tools) > 0 {
		params.Tools = toSDKTools(req.Tools)
	}

	// 2. 透传请求级 HTTPClient（例如单测中注入信任自签名证书的 TLS 客户端）。
	var opts []option.RequestOption
	if c.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(c.HTTPClient))
	}

	// 3. 发起 HTTP 调用并校验服务端是否返回了至少一个候选项。
	resp, err := c.client.Chat.Completions.New(ctx, params, opts...)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("chat completion failed: %w", err)
	}
	if len(resp.Choices) == 0 {
		return ChatResponse{}, fmt.Errorf("chat api returned empty choices")
	}

	// 4. 提取首条候选回复的基础字段，角色为空时补回默认值 "assistant"。
	sdkMsg := resp.Choices[0].Message
	msg := Message{
		Role:    string(sdkMsg.Role),
		Content: sdkMsg.Content,
	}
	if msg.Role == "" {
		msg.Role = "assistant"
	}

	// 5. 提取扩展字段 reasoning_content：
	// openai-go 对未在结构体中显式声明的扩展字段不会置 Valid()==true，
	// 因此这里直接检查 Raw() 是否非空且非 "null"，再用 json.Unmarshal 还原字符串。
	if field, ok := sdkMsg.JSON.ExtraFields["reasoning_content"]; ok {
		if raw := field.Raw(); raw != "" && raw != "null" {
			var rc string
			if err := json.Unmarshal([]byte(raw), &rc); err == nil {
				msg.ReasoningContent = rc
			}
		}
	}

	// 6. 将 SDK 返回的 ToolCalls 转换为内部扁平结构，缺省 Type 统一补为 "function"。
	if len(sdkMsg.ToolCalls) > 0 {
		msg.ToolCalls = make([]ToolCall, 0, len(sdkMsg.ToolCalls))
		for _, tc := range sdkMsg.ToolCalls {
			tcType := string(tc.Type)
			if tcType == "" {
				tcType = "function"
			}
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID:   tc.ID,
				Type: tcType,
				Function: FunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}
	}

	// 7. 组装统一响应并带上真实 token 统计，供主循环判断是否需要清理或压缩上下文。
	return ChatResponse{
		Message: msg,
		Usage: Usage{
			PromptTokens:     int(resp.Usage.PromptTokens),
			CompletionTokens: int(resp.Usage.CompletionTokens),
			TotalTokens:      int(resp.Usage.TotalTokens),
		},
	}, nil
}

// ChatStream 通过官方 openai-go/v4 NewStreaming 发送流式请求，
// 实时回调 reasoning_content 与 content 增量，最终返回完整的 ChatResponse。
func (c *OpenAIClient) ChatStream(ctx context.Context, req ChatRequest, onDelta func(StreamDelta)) (ChatResponse, error) {
	params := openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(req.Model),
		Messages: toSDKMessages(req.Messages),
		StreamOptions: openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: openai.Bool(true),
		},
	}
	if len(req.Tools) > 0 {
		params.Tools = toSDKTools(req.Tools)
	}

	var opts []option.RequestOption
	if c.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(c.HTTPClient))
	}

	stream := c.client.Chat.Completions.NewStreaming(ctx, params, opts...)
	defer stream.Close()

	var (
		acc          openai.ChatCompletionAccumulator
		reasoningBuf strings.Builder
	)
	for stream.Next() {
		chunk := stream.Current()
		acc.AddChunk(chunk)
		if len(chunk.Choices) == 0 {
			continue
		}
		delta := chunk.Choices[0].Delta
		deltaContent := delta.Content
		deltaReasoning := ""
		if field, ok := delta.JSON.ExtraFields["reasoning_content"]; ok {
			if raw := field.Raw(); raw != "" && raw != "null" {
				var rc string
				if err := json.Unmarshal([]byte(raw), &rc); err == nil {
					deltaReasoning = rc
				}
			}
		}
		if deltaReasoning != "" {
			reasoningBuf.WriteString(deltaReasoning)
		}
		if onDelta != nil && (deltaContent != "" || deltaReasoning != "") {
			onDelta(StreamDelta{
				Content:          deltaContent,
				ReasoningContent: deltaReasoning,
			})
		}
	}
	if err := stream.Err(); err != nil {
		return ChatResponse{}, fmt.Errorf("chat stream failed: %w", err)
	}
	if len(acc.Choices) == 0 {
		return ChatResponse{}, fmt.Errorf("chat stream returned empty choices")
	}

	sdkMsg := acc.Choices[0].Message
	msg := Message{
		Role:             string(sdkMsg.Role),
		Content:          sdkMsg.Content,
		ReasoningContent: reasoningBuf.String(),
	}
	if msg.Role == "" {
		msg.Role = "assistant"
	}
	if len(sdkMsg.ToolCalls) > 0 {
		msg.ToolCalls = make([]ToolCall, 0, len(sdkMsg.ToolCalls))
		for _, tc := range sdkMsg.ToolCalls {
			tcType := string(tc.Type)
			if tcType == "" {
				tcType = "function"
			}
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID:   tc.ID,
				Type: tcType,
				Function: FunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}
	}

	return ChatResponse{
		Message: msg,
		Usage: Usage{
			PromptTokens:     int(acc.Usage.PromptTokens),
			CompletionTokens: int(acc.Usage.CompletionTokens),
			TotalTokens:      int(acc.Usage.TotalTokens),
		},
	}, nil
}

type headerTransport struct {
	base      http.RoundTripper
	headers   map[string]string
	printCurl bool
	logFn     func(string) // 为空时默认使用 fmt.Println
}

func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	for k, v := range t.headers {
		if r.Header.Get(k) == "" { // 调用方没单独指定时才补默认值
			r.Header.Set(k, v)
		}
	}
	if t.printCurl {
		if curlCmd, err := buildCurlCommand(r); err == nil {
			logFn := t.logFn
			if logFn == nil {
				logFn = func(s string) { fmt.Println(s) }
			}
			logFn(curlCmd)
		}
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

// buildCurlCommand 将 HTTP 请求格式化为可直接复制执行的 curl 命令。
// 读取 req.Body 后会将其原样回填，并重建 GetBody，确保下游发送的请求体完整。
func buildCurlCommand(req *http.Request) (string, error) {
	var bodyBytes []byte
	if req.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return "", err
		}
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bodyBytes)), nil
		}
	}

	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	parts := []string{
		fmt.Sprintf("curl -X %s %s", method, shellQuote(req.URL.String())),
	}

	keys := make([]string, 0, len(req.Header))
	for k := range req.Header {
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range req.Header[k] {
			parts = append(parts, "-H "+shellQuote(k+": "+v))
		}
	}

	if len(bodyBytes) > 0 {
		parts = append(parts, "--data-raw "+shellQuote(string(bodyBytes)))
	}
	return strings.Join(parts, " \\\n  "), nil
}

// shellQuote 使用 POSIX 单引号对参数做安全转义。
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
