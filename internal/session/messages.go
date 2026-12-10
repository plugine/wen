package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"unicode/utf8"

	"wen/internal/core"
)

// SessionDir 在 home/sessions/<日期>/<id> 中定位会话目录，返回绝对路径。
func SessionDir(home, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("session: 空会话 id")
	}
	root := filepath.Join(home, "sessions")
	dates, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}
	for _, d := range dates {
		if !d.IsDir() {
			continue
		}
		p := filepath.Join(root, d.Name(), id)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return filepath.Abs(p)
		}
	}
	return "", fmt.Errorf("session: 未找到会话目录 %s", id)
}

// storedMessage 与 audit 包 messages.json 的持久化形态保持一致
// （session 不依赖 audit，故各自声明同一 JSON 契约）。
type storedMessage struct {
	Role       string          `json:"role"`
	Content    string          `json:"content,omitempty"`
	ToolCalls  []core.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

// LoadMessages 读取会话的 messages.json 快照。
// 图片在写入时已替换为占位文本，这里按普通 content 读回。
func LoadMessages(home, id string) ([]core.Message, error) {
	dir, err := SessionDir(home, id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "messages.json"))
	if err != nil {
		return nil, err
	}
	var stored []storedMessage
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, fmt.Errorf("session: parse messages.json: %w", err)
	}
	msgs := make([]core.Message, 0, len(stored))
	for _, sm := range stored {
		msgs = append(msgs, core.Message{
			Role:       sm.Role,
			Content:    sm.Content,
			ToolCalls:  sm.ToolCalls,
			ToolCallID: sm.ToolCallID,
		})
	}
	return msgs, nil
}

// TailMessages 供 -c/--continue 使用：取最后 n 条消息，并保证总字节数
// （按 content + tool_calls 估算）不超过 maxBytes：先从最旧一条开始丢弃；
// 只剩一条仍超限时截断其 content（rune 安全）。maxBytes<=0 表示不限。
func TailMessages(msgs []core.Message, n int, maxBytes int) []core.Message {
	if n <= 0 || len(msgs) == 0 {
		return nil
	}
	if n > len(msgs) {
		n = len(msgs)
	}
	out := append([]core.Message(nil), msgs[len(msgs)-n:]...)
	if maxBytes <= 0 {
		return out
	}
	total := 0
	for _, m := range out {
		total += messageBytes(m)
	}
	for total > maxBytes && len(out) > 1 {
		total -= messageBytes(out[0])
		out = out[1:]
	}
	if total > maxBytes && len(out) == 1 {
		m := &out[0]
		excess := total - maxBytes
		if excess >= len(m.Content) {
			m.Content = ""
		} else {
			limit := len(m.Content) - excess
			for limit > 0 && !utf8.RuneStart(m.Content[limit]) {
				limit--
			}
			m.Content = m.Content[:limit]
		}
	}
	return out
}

// messageBytes 估算一条消息序列化后的字节量（含 tool_calls 与固定开销）。
func messageBytes(m core.Message) int {
	n := len(m.Role) + len(m.Content) + len(m.ToolCallID) + 32
	for _, tc := range m.ToolCalls {
		n += len(tc.ID) + len(tc.Name) + len(tc.Arguments) + 16
	}
	return n
}
