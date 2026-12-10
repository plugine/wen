package llm

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wen/internal/core"
)

// TestSmokeRealServer hits the real OpenAI-compatible endpoint once.
// It is skipped unless WEN_LLM_SMOKE=1. Credentials are read from the
// project .env (MASS_KEY) and are never printed, logged or embedded in
// failure messages.
func TestSmokeRealServer(t *testing.T) {
	if os.Getenv("WEN_LLM_SMOKE") != "1" {
		t.Skip("set WEN_LLM_SMOKE=1 to run the real-server smoke test")
	}
	env := readDotEnv(t, filepath.Join("..", "..", ".env"))
	key := env["MASS_KEY"]
	if key == "" {
		t.Fatal("MASS_KEY not found in project .env")
	}
	base := env["MASS_API"]
	if base == "" {
		base = "https://api.fireworks.ai/inference/v1"
	}
	model := env["MASS_MODEL"]
	if model == "" {
		model = "accounts/fireworks/models/deepseek-v4p1-flash"
	}
	redact := func(s string) string { return strings.ReplaceAll(s, key, "***") }

	cl := New(Config{BaseURL: base, APIKey: key, Model: model, VisionModel: model})
	req := core.ChatRequest{
		Messages: []core.Message{
			{Role: "system", Content: "你是终端 Agent。需要执行命令时必须调用 shell 工具，不要直接回答。"},
			{Role: "user", Content: "统计当前目录有多少个文件。请调用 shell 工具完成。"},
		},
		Tools: []core.FuncSchema{{
			Name:        "shell",
			Description: "执行一条 bash 命令并返回合并的 stdout/stderr 与退出码",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string", "description": "要执行的 bash 命令"},
					"intent":  map[string]any{"type": "string", "description": "不超过16字的目的说明"},
				},
				"required": []string{"command", "intent"},
			},
		}},
		MaxTokens:   512,
		Temperature: 0.2,
	}

	var contentDeltas, toolNameEvents, toolArgDeltas int
	resp, err := cl.Chat(context.Background(), req, func(ev core.StreamEvent) {
		if ev.ContentDelta != "" {
			contentDeltas++
		}
		if ev.ToolName != "" {
			toolNameEvents++
		}
		if ev.ToolArgsDelta != "" {
			toolArgDeltas++
		}
	})
	if err != nil {
		if strings.Contains(err.Error(), key) {
			t.Fatal("API key leaked into error text")
		}
		t.Fatalf("real Chat failed: %s", redact(err.Error()))
	}
	if strings.Contains(resp.Content, key) || strings.Contains(resp.Reasoning, key) {
		t.Fatal("API key leaked into response text")
	}
	if len(resp.ToolCalls) == 0 {
		t.Fatalf("expected aggregated tool_calls, got none (finish_reason=%s content=%q)", resp.FinishReason, redact(resp.Content))
	}
	tc := resp.ToolCalls[0]
	if tc.ID == "" || tc.Name != "shell" {
		t.Errorf("tool call = %+v", tc)
	}
	if !json.Valid([]byte(tc.Arguments)) {
		t.Errorf("aggregated arguments are not valid JSON: %q", redact(tc.Arguments))
	}
	if resp.Usage.Total() <= 0 {
		t.Errorf("usage missing: %+v", resp.Usage)
	}
	if resp.FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", resp.FinishReason)
	}
	if toolNameEvents != len(resp.ToolCalls) {
		t.Errorf("tool name events = %d, want %d", toolNameEvents, len(resp.ToolCalls))
	}
	t.Logf("SMOKE OK model=%s finish_reason=%s usage={prompt:%d completion:%d cached:%d} first_token_ms=%d duration_ms=%d tool_calls=%d (name=%s args_valid=true) events={content:%d tool_name:%d tool_args:%d}",
		resp.Model, resp.FinishReason,
		resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Usage.CachedTokens,
		resp.FirstTokenMS, resp.DurationMS, len(resp.ToolCalls), tc.Name,
		contentDeltas, toolNameEvents, toolArgDeltas)
	if cost, ok := cl.Cost(resp.Model, resp.Usage); ok {
		t.Logf("cost estimate: ¥%.6f", cost)
	} else {
		t.Logf("cost estimate: — (model %q not in pricing table)", resp.Model)
	}
}

// readDotEnv parses simple KEY=VALUE lines (comments and quotes tolerated).
func readDotEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read .env: %v", err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	return out
}
