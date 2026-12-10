// Package core defines the shared contracts between wen modules.
// Dependency direction: every other internal package may import core,
// core imports nothing from wen.
package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"time"
)

// Image is a raw image attachment (png/jpg/webp/gif). The llm package
// converts it to a base64 data URL inside a user message.
type Image struct {
	MIME string
	Data []byte
}

// ToolResult is the uniform result of every tool.
// Summary: one line for the model. Data: structured text for the model
// (already truncated to the output limit). Meta carries duration_ms,
// exit_code, truncated, blob path, changes, etc.
type ToolResult struct {
	OK      bool           `json:"ok"`
	Summary string         `json:"summary"`
	Data    string         `json:"data,omitempty"`
	Error   string         `json:"error,omitempty"`
	Meta    map[string]any `json:"meta,omitempty"`
	Images  []Image        `json:"-"` // appended as user messages by agent
}

// Change describes one filesystem mutation, used for undo hints and audit.
type Change struct {
	Kind        string   `json:"kind"` // create|overwrite|append|edit|delete|move
	Path        string   `json:"path"` // affected abs path (move: destination)
	From        string   `json:"from,omitempty"`
	TrashPath   string   `json:"trash_path,omitempty"`
	BlobPath    string   `json:"blob_path,omitempty"` // pre-change content
	CreatedDirs []string `json:"created_dirs,omitempty"`
}

// ToolCall is one aggregated function call from the model.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // raw JSON string
}

// Message is one chat message. Images only valid on role=user.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	Images     []Image    `json:"-"`
	ToolCalls  []ToolCall `json:"-"`
	ToolCallID string     `json:"-"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	CachedTokens     int `json:"cached_tokens"`
}

func (u Usage) Total() int { return u.PromptTokens + u.CompletionTokens }

// FuncSchema is one OpenAI function tool schema.
type FuncSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// Verdict is the redline gate's outcome for one pending tool call
// (design-fast.md §2). Only two outcomes exist: execute, or refuse with
// a one-line reason fed back to the model. No risk levels, no categories,
// no human approval — the model is trusted by default.
type Verdict struct {
	Execute bool     `json:"execute"`
	Refusal string   `json:"refusal,omitempty"` // non-empty: fed back as the tool error
	Rule    string   `json:"rule"`              // redline rule hit, or "trusted*" (audit)
	Paths   []string `json:"paths,omitempty"`   // resolved targets (delete tool) for session/undo
}

// Recorder is the audit sink. Events must be durable before the
// corresponding action executes (write-ahead).
type Recorder interface {
	ID() string                                  // session id
	Event(kind string, payload map[string]any)   // append one event, redacted, flushed
	Blob(data []byte, ext string) string         // store big payload, return abs path ("" if no-audit)
	Dir() string                                 // session dir ("" if no-audit)
	Flush(timeout time.Duration)                 // bounded flush of async writes
}

// Tool is one executable capability.
type Tool interface {
	Name() string
	Schema() FuncSchema
	Run(ctx context.Context, args map[string]any) ToolResult
}

// StreamEvent drives the status line while the response streams in.
type StreamEvent struct {
	ContentDelta  string
	ToolIndex     int
	ToolName      string // only on first fragment of a call
	ToolArgsDelta string
}

type ChatRequest struct {
	Messages    []Message
	Tools       []FuncSchema
	ToolChoice  string // "auto" | "none"
	MaxTokens   int
	Temperature float64
	Model       string // override; empty = client default routing
	Vision      bool   // force vision model
}

type ChatResponse struct {
	Content      string
	Reasoning    string // audit only, never displayed or fed back
	ToolCalls    []ToolCall
	FinishReason string
	Usage        Usage
	Model        string
	FirstTokenMS int64
	DurationMS   int64
}

type LLMClient interface {
	Chat(ctx context.Context, req ChatRequest, onEvent func(StreamEvent)) (ChatResponse, error)
}

// ProjectSlug returns the memory-file slug for a project root:
// 8-hex short hash + "-" + basename.
func ProjectSlug(root string) string {
	h := sha256.Sum256([]byte(root))
	return fmt.Sprintf("%x-%s", h[:4], filepath.Base(root))
}

// Intent extracts the mandatory intent field from decoded tool args.
func Intent(args map[string]any) string {
	if s, ok := args["intent"].(string); ok {
		return s
	}
	return ""
}

// NewID returns a sortable ULID-style id (26 chars Crockford base32):
// 48-bit millisecond timestamp + 80 bits of randomness.
func NewID() string {
	const enc = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var b [16]byte
	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	_, _ = rand.Read(b[6:])
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		out[i] = enc[b[15]&31]
		for j := 15; j > 0; j-- {
			b[j] = (b[j] >> 5) | (b[j-1] << 3)
		}
		b[0] >>= 5
	}
	return string(out)
}