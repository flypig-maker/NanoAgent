// 运行时配置与环境变量默认值加载。
package engine

import (
	"fmt"
	"os"
	"path/filepath"

	"nanoagent/internal/fsutil"
)

const (
	DefaultModel     = "qwen-plus"
	DefaultMaxSteps  = 20    // 单轮最大工具循环步数
	DefaultSoftLimit = 16000 // 软上限：触发免费折叠旧工具结果
	DefaultHardLimit = 24000 // 硬上限：触发模型摘要压缩
)

// Config 保存 NanoAgent 引擎运行时配置。
type Config struct {
	Workspace string       // 允许 Agent 操作的工作区目录
	StateDir  string       // 状态目录（会话、任务、MCP 配置、长期记忆，位于工作区外）
	Model     string       // 默认模型名称
	MaxSteps  int          // 单轮最大循环步数
	SoftLimit int          // 折叠旧工具结果的 prompt_tokens 阈值
	HardLimit int          // 摘要压缩的 prompt_tokens 阈值
	Log       func(string) // 日志回调
}

// DefaultConfigFromEnv 从当前进程环境变量加载默认配置。
func DefaultConfigFromEnv() Config {
	ws := os.Getenv("NANO_WORKSPACE")
	if ws == "" {
		if cwd, err := os.Getwd(); err == nil {
			ws = cwd
		} else {
			ws = "."
		}
	}

	stateDir := os.Getenv("NANO_STATE_DIR")
	if stateDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			stateDir = filepath.Join(home, ".nano-agent")
		} else {
			stateDir = filepath.Join(".", ".nano-agent")
		}
	}

	model := os.Getenv("MODEL")
	if model == "" {
		model = DefaultModel
	}
	return Config{
		Workspace: ws,
		StateDir:  stateDir,
		Model:     model,
		MaxSteps:  DefaultMaxSteps,
		SoftLimit: DefaultSoftLimit,
		HardLimit: DefaultHardLimit,
		Log:       func(s string) { fmt.Println(s) },
	}
}

func (c *Config) normalize() {
	if c.Workspace == "" {
		if cwd, err := os.Getwd(); err == nil {
			c.Workspace = cwd
		} else {
			c.Workspace = "."
		}
	}
	if resolved, err := fsutil.EvalPath(c.Workspace); err == nil {
		c.Workspace = resolved
	} else if abs, err := filepath.Abs(c.Workspace); err == nil {
		c.Workspace = abs
	}

	if c.StateDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			c.StateDir = filepath.Join(home, ".nano-agent")
		} else {
			c.StateDir = filepath.Join(".", ".nano-agent")
		}
	}
	if resolved, err := fsutil.EvalPath(c.StateDir); err == nil {
		c.StateDir = resolved
	} else if abs, err := filepath.Abs(c.StateDir); err == nil {
		c.StateDir = abs
	}

	if c.Model == "" {
		c.Model = DefaultModel
	}
	if c.MaxSteps <= 0 {
		c.MaxSteps = DefaultMaxSteps
	}
	if c.SoftLimit <= 0 {
		c.SoftLimit = DefaultSoftLimit
	}
	if c.HardLimit <= 0 {
		c.HardLimit = DefaultHardLimit
	}
	if c.Log == nil {
		c.Log = func(s string) { fmt.Println(s) }
	}
}
