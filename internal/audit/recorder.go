// Package audit implements the write-ahead audit recorder (design 4.10).
// 目录布局：home/sessions/<YYYY-MM-DD>/<sessionID>/{meta.json,events.jsonl,
// messages.json,blobs/001.txt…}，目录 0700、文件 0600。
// 依赖方向：只依赖 core 与标准库，不依赖 session/memory。
package audit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"wen/internal/core"
)

// events.jsonl 事件类型常量（design 4.10 全列表）。
const (
	TaskStart      = "task_start"
	ContextBuilt   = "context_built"
	LLMRequest     = "llm_request"
	LLMFirstToken  = "llm_first_token"
	LLMResponse    = "llm_response"
	ToolCall       = "tool_call"
	PolicyDecision = "policy_decision"
	Approval       = "approval"
	ToolResult     = "tool_result"
	PostVerify     = "post_verify"
	VerifyGate     = "verify_gate"
	BudgetWarning  = "budget_warning"
	LoopDetected   = "loop_detected"
	Final          = "final"
	MemoryWrite    = "memory_write"
	Error          = "error"
	TaskEnd        = "task_end"
)

// Recorder 实现 core.Recorder。事件在动作执行前 Write（先写后执行的
// write-ahead 语义，进程崩溃后仍可读）；不再对每条事件做 fsync——
// Sync 只在 Flush 时做一次，避免每条事件都承担一次磁盘同步延迟。
// 审计失败绝不影响任务本身，因此写错误一律静默吞掉。
type Recorder struct {
	id      string
	dir     string // 会话目录绝对路径；noAudit 时为 ""
	noAudit bool
	start   time.Time

	mu     sync.Mutex
	seq    int64
	events *os.File
	blobN  int
}

var _ core.Recorder = (*Recorder)(nil)

// NewRecorder 创建会话记录器。home 为 ~/.wen。
// noAudit=true 时为纯 no-op：Event/Blob/WriteMeta/WriteMessages 均不落盘，
// Blob/Dir 返回 ""；极简 index 行由调用方通过 session.AppendIndex 另行写入。
func NewRecorder(home, sessionID string, noAudit bool) (*Recorder, error) {
	if sessionID == "" {
		sessionID = core.NewID()
	}
	r := &Recorder{id: sessionID, noAudit: noAudit, start: time.Now()}
	if noAudit {
		return r, nil
	}
	dir := filepath.Join(home, "sessions", r.start.Format("2006-01-02"), sessionID)
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("audit: resolve session dir: %w", err)
	}
	r.dir = abs
	if err := os.MkdirAll(filepath.Join(abs, "blobs"), 0700); err != nil {
		return nil, fmt.Errorf("audit: create session dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(abs, "events.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("audit: open events.jsonl: %w", err)
	}
	r.events = f
	return r, nil
}

// ID 返回会话 id。
func (r *Recorder) ID() string { return r.id }

// Dir 返回会话目录绝对路径；noAudit 时为 ""。
func (r *Recorder) Dir() string { return r.dir }

// Event 追加一条事件：自动附加单调递增 seq、相对创建时刻的毫秒 ms、kind、
// payload；序列化后整行 Redact 脱敏，然后追加写（不逐条 Sync）。
func (r *Recorder) Event(kind string, payload map[string]any) {
	if r.noAudit || r.events == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	line, err := json.Marshal(map[string]any{
		"seq":     r.seq,
		"ms":      time.Since(r.start).Milliseconds(),
		"kind":    kind,
		"payload": payload,
	})
	if err != nil {
		return
	}
	line = append([]byte(Redact(string(line))), '\n')
	_, _ = r.events.Write(line)
}

// Blob 存储大载荷到 blobs/NNN.<ext>（编号递增），返回绝对路径。
// noAudit 或写入失败返回 ""。ext 只保留字母数字，空则用 txt。
func (r *Recorder) Blob(data []byte, ext string) string {
	if r.noAudit {
		return ""
	}
	var clean strings.Builder
	for _, c := range ext {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			clean.WriteRune(c)
		}
	}
	if clean.Len() == 0 {
		clean.WriteString("txt")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blobN++
	path := filepath.Join(r.dir, "blobs", fmt.Sprintf("%03d.%s", r.blobN, clean.String()))
	if err := os.WriteFile(path, data, 0600); err != nil {
		return ""
	}
	return path
}

// Flush 有界 flush。事件写入已交给 OS，这里做一次 Sync 落盘，
// 并保证最多阻塞 timeout（超时则放弃等待，后台 goroutine 自行完成）。
func (r *Recorder) Flush(timeout time.Duration) {
	if r.noAudit || r.events == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		r.mu.Lock()
		_ = r.events.Sync()
		r.mu.Unlock()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// WriteMeta 写 meta.json（目标、结果、状态、usage、成本等）。
// noAudit 时不落盘，直接返回 nil。内容同样先脱敏。
func (r *Recorder) WriteMeta(meta map[string]any) error {
	if r.noAudit {
		return nil
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(r.dir, "meta.json"), []byte(Redact(string(data))))
}

// storedMessage 是 messages.json 的持久化形态：
// core.Message 的 Images/ToolCalls/ToolCallID 都带 json:"-"，
// 这里显式展开 ToolCalls/ToolCallID 以便回放，Images 替换为占位文本。
type storedMessage struct {
	Role       string          `json:"role"`
	Content    string          `json:"content,omitempty"`
	ToolCalls  []core.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

// WriteMessages 写最终消息数组快照 messages.json。
// 每张图片替换为占位文本 "[image: mime, N bytes]"（追加在 content 后）。
// noAudit 时不落盘，直接返回 nil。
func (r *Recorder) WriteMessages(msgs []core.Message) error {
	if r.noAudit {
		return nil
	}
	out := make([]storedMessage, 0, len(msgs))
	for _, m := range msgs {
		sm := storedMessage{Role: m.Role, Content: m.Content, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID}
		for _, img := range m.Images {
			ph := fmt.Sprintf("[image: %s, %d bytes]", img.MIME, len(img.Data))
			if sm.Content == "" {
				sm.Content = ph
			} else {
				sm.Content += "\n" + ph
			}
		}
		out = append(out, sm)
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(r.dir, "messages.json"), []byte(Redact(string(data))))
}

// atomicWrite 以 temp+rename 原子写入文件，权限 0600。
func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // rename 成功后 Remove 会失败，无副作用
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
