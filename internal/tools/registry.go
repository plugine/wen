// Package tools implements wen's seven agent tools:
// shell, read, write, edit, delete, ls, memo (design.md §4.4).
//
// Conventions shared by every tool:
//   - relative paths resolve against Options.Cwd (no chroot; the policy
//     layer escalates out-of-scope paths, tools do not refuse them except
//     for delete's hard red lines);
//   - results use core.ToolResult: Summary is one Chinese line for the
//     model, Data is structured text already truncated to the output
//     limit, Meta carries duration_ms / exit_code / truncated / blob /
//     changes;
//   - every schema has a mandatory `intent` field for the status line.
package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"wen/internal/core"
)

// Options configures the registry. Home is the ~/.wen state directory.
type Options struct {
	Cwd, GitRoot, Home string // Home = ~/.wen 状态目录
	SessionID          string
	Rec                core.Recorder // 审计 blob；可能为 no-op 实现，Blob 返回 ""
	ShellTimeoutMS     int           // 默认 20000，上限 120000
	OutputLimitKB      int           // 默认 8
	LoginShell         bool
	DryRun             bool // -n：write/edit/delete 返回拒绝（shell 为提示性约束）
}

// Registry owns the seven tools and the shared truncation helper.
type Registry struct {
	o      Options
	tools  []core.Tool
	byName map[string]core.Tool
}

// NewRegistry normalizes options and builds the fixed tool set.
func NewRegistry(o Options) *Registry {
	if o.Cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			o.Cwd = wd
		} else {
			o.Cwd = "/"
		}
	}
	o.Cwd = filepath.Clean(o.Cwd)
	if o.GitRoot != "" {
		o.GitRoot = filepath.Clean(o.GitRoot)
	}
	if o.Home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			o.Home = filepath.Join(h, ".wen")
		}
	}
	if o.ShellTimeoutMS <= 0 {
		o.ShellTimeoutMS = 20000
	}
	if o.ShellTimeoutMS > 120000 {
		o.ShellTimeoutMS = 120000
	}
	if o.OutputLimitKB <= 0 {
		o.OutputLimitKB = 8
	}
	if o.SessionID == "" && o.Rec != nil {
		o.SessionID = o.Rec.ID()
	}
	r := &Registry{o: o, byName: map[string]core.Tool{}}
	// 固定顺序：shell,read,write,edit,delete,ls,memo
	r.tools = []core.Tool{
		&shellTool{r: r},
		&readTool{r: r},
		&writeTool{r: r},
		&editTool{r: r},
		&deleteTool{r: r},
		&lsTool{r: r},
		&memoTool{r: r},
	}
	if o.DryRun {
		// -n：结构化写工具保留在 schema 中但一律拒绝，让模型拿到
		// 结构化拒绝反馈而不是"未知工具"。shell 只靠 prompt 约束。
		for i, t := range r.tools {
			switch t.Name() {
			case "write", "edit", "delete":
				r.tools[i] = dryRunGuard{t}
			}
		}
	}
	for _, t := range r.tools {
		r.byName[t.Name()] = t
	}
	return r
}

// dryRunGuard wraps a mutating tool and refuses every call (-n).
type dryRunGuard struct{ core.Tool }

func (g dryRunGuard) Run(ctx context.Context, args map[string]any) core.ToolResult {
	return core.ToolResult{
		OK:      false,
		Summary: "dry-run 拒绝写操作",
		Error:   "dry-run 模式：此写操作已被禁用。请改用只读方案或直接给出计划/结论",
	}
}

// Get returns the named tool, or nil when unknown.
func (r *Registry) Get(name string) core.Tool { return r.byName[name] }

// All returns the tools in fixed order: shell,read,write,edit,delete,ls,memo.
func (r *Registry) All() []core.Tool {
	out := make([]core.Tool, len(r.tools))
	copy(out, r.tools)
	return out
}

// Schemas returns the function schemas in the same fixed order.
func (r *Registry) Schemas() []core.FuncSchema {
	out := make([]core.FuncSchema, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t.Schema())
	}
	return out
}

// Truncate caps model-visible output at OutputLimitKB*1024 bytes:
// head 2KB + elision notice + tail 5KB; the full text goes to an audit
// blob whose path is embedded in the notice (omitted when Rec is no-op).
// Reused by the agent loop for its own oversized payloads.
func (r *Registry) Truncate(out string) (text string, truncated bool, blobPath string) {
	limit := r.o.OutputLimitKB * 1024
	if len(out) <= limit {
		return out, false, ""
	}
	head, tail := 2048, 5120
	if limit < head+tail { // tiny configured limit: keep proportions sane
		head = limit / 4
		tail = limit - head
	}
	blobPath = r.blob([]byte(out), "txt")
	omitted := len(out) - head - tail
	var note string
	if blobPath != "" {
		note = fmt.Sprintf("\n…[截断 %d 字节，完整输出: %s，可用 read 查看；建议用更精确命令缩小范围]…\n", omitted, blobPath)
	} else {
		note = fmt.Sprintf("\n…[截断 %d 字节，建议用更精确命令缩小范围]…\n", omitted)
	}
	return out[:head] + note + out[len(out)-tail:], true, blobPath
}

// blob stores an audit payload, tolerating a nil / no-op Recorder.
func (r *Registry) blob(data []byte, ext string) string {
	if r.o.Rec == nil {
		return ""
	}
	return r.o.Rec.Blob(data, ext)
}

// ---- schema building helpers (keep descriptions short: ~550 tokens total) ----

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func enumProp(desc string, values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": desc}
}

func objParams(props map[string]any, required ...string) map[string]any {
	props["intent"] = strProp("≤16字动作短句，用于状态行")
	return map[string]any{
		"type":       "object",
		"properties": props,
		"required":   append(required, "intent"),
	}
}
