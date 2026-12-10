package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wen/internal/core"
)

// Recorded-style SSE replay: heartbeat comment, role-only chunk, content,
// fragmented tool_calls (two calls, index-aggregated), a "data:" line
// without space, empty-choices usage chunk with cached tokens, [DONE].
const toolReplay = ": heartbeat\n" +
	"\n" +
	`data: {"model":"qwen-flash","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}` + "\n\n" +
	`data: {"choices":[{"index":0,"delta":{"content":"我先统计"}}]}` + "\n\n" +
	`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"shell","arguments":""}}]}}]}` + "\n\n" +
	`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":"}}]}}]}` + "\n\n" +
	`data:{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls | wc -l\",\"intent\":\"统计文件\"}"}}]}}]}` + "\n\n" +
	`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"ls","arguments":"{\"path\":\".\"} \n"}}]}}]}` + "\n\n" +
	`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
	`data: {"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":45,"prompt_tokens_details":{"cached_tokens":80}}}` + "\n\n" +
	"data: [DONE]\n\n"

const reasoningReplay = `data: {"choices":[{"index":0,"delta":{"reasoning_content":"思考中"}}]}` + "\n\n" +
	`data: {"choices":[{"index":0,"delta":{"content":"答案"}}]}` + "\n\n" +
	`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
	`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2}}` + "\n\n" +
	"data: [DONE]\n\n"

func testClient(url string) *Client {
	return New(Config{
		BaseURL: url, APIKey: "test-key-123",
		Model: "qwen-flash", VisionModel: "qwen3-vl-plus",
		RoundTimeout: 5 * time.Second, FirstByteTimeout: 2 * time.Second,
	})
}

func replayServer(t *testing.T, replay string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, replay)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSSEToolCallAggregation(t *testing.T) {
	srv := replayServer(t, toolReplay, nil)
	cl := testClient(srv.URL)

	var contentDeltas []string
	var toolEvents []core.StreamEvent
	resp, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "数文件"}},
	}, func(ev core.StreamEvent) {
		if ev.ContentDelta != "" {
			contentDeltas = append(contentDeltas, ev.ContentDelta)
		}
		if ev.ToolName != "" || ev.ToolArgsDelta != "" || ev.ToolIndex != 0 {
			toolEvents = append(toolEvents, ev)
		}
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "我先统计" {
		t.Errorf("content = %q", resp.Content)
	}
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("tool_calls = %+v", resp.ToolCalls)
	}
	tc0, tc1 := resp.ToolCalls[0], resp.ToolCalls[1]
	if tc0.ID != "call_1" || tc0.Name != "shell" || tc0.Arguments != `{"command":"ls | wc -l","intent":"统计文件"}` {
		t.Errorf("tool0 = %+v", tc0)
	}
	if tc1.ID != "call_2" || tc1.Name != "ls" || tc1.Arguments != `{"path":"."}` {
		t.Errorf("tool1 = %+v (arguments must be trimmed)", tc1)
	}
	if resp.FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %q", resp.FinishReason)
	}
	wantUsage := core.Usage{PromptTokens: 120, CompletionTokens: 45, CachedTokens: 80}
	if resp.Usage != wantUsage {
		t.Errorf("usage = %+v, want %+v", resp.Usage, wantUsage)
	}
	if resp.Model != "qwen-flash" {
		t.Errorf("model = %q", resp.Model)
	}
	if resp.FirstTokenMS < 0 || resp.DurationMS < resp.FirstTokenMS {
		t.Errorf("timing: first=%d duration=%d", resp.FirstTokenMS, resp.DurationMS)
	}
	if len(contentDeltas) != 1 || contentDeltas[0] != "我先统计" {
		t.Errorf("content deltas = %v", contentDeltas)
	}
	// 4 tool fragments -> 4 events; name only on first fragment of each call.
	if len(toolEvents) != 4 {
		t.Fatalf("tool events = %+v", toolEvents)
	}
	names := 0
	for _, ev := range toolEvents {
		if ev.ToolName != "" {
			names++
		}
	}
	if names != 2 || toolEvents[0].ToolName != "shell" || toolEvents[3].ToolName != "ls" {
		t.Errorf("tool name events = %+v", toolEvents)
	}
	if toolEvents[1].ToolArgsDelta != `{"command":` || toolEvents[2].ToolArgsDelta != `"ls | wc -l","intent":"统计文件"}` {
		t.Errorf("args deltas = %+v", toolEvents)
	}
}

func TestSSEReasoningNotEchoed(t *testing.T) {
	srv := replayServer(t, reasoningReplay, nil)
	cl := testClient(srv.URL)
	var events []core.StreamEvent
	resp, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, func(ev core.StreamEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Reasoning != "思考中" {
		t.Errorf("reasoning = %q", resp.Reasoning)
	}
	if resp.Content != "答案" || resp.FinishReason != "stop" {
		t.Errorf("resp = %+v", resp)
	}
	if len(events) != 1 || events[0].ContentDelta != "答案" {
		t.Errorf("reasoning must not be echoed: events = %+v", events)
	}
}

func TestStreamBreakAfterPartialToolsNoRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"shell","arguments":"{\"comm"}}]}}]}`+"\n\n")
		fl.Flush()
		panic(http.ErrAbortHandler) // break the connection mid-stream
	}))
	t.Cleanup(srv.Close)
	cl := testClient(srv.URL)
	_, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, nil)
	if !errors.Is(err, ErrPartialStream) {
		t.Fatalf("err = %v, want ErrPartialStream", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("requests = %d, want 1 (no retry after partial tool_calls)", n)
	}
}

func TestStreamBreakBeforeToolsRetries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fl := w.(http.Flusher)
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"部分"}}]}`+"\n\n")
			fl.Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, reasoningReplay)
	}))
	t.Cleanup(srv.Close)
	cl := testClient(srv.URL)
	resp, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "答案" {
		t.Errorf("content = %q", resp.Content)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}

func TestAuthErrorNoRetryAndRedaction(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		// Server echoes the key back; it must never reach the caller.
		_, _ = io.WriteString(w, `{"error":{"message":"invalid api key test-key-123"}}`)
	}))
	t.Cleanup(srv.Close)
	cl := testClient(srv.URL)
	_, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, nil)
	if !IsAuth(err) {
		t.Fatalf("err = %v, want auth APIError", err)
	}
	if strings.Contains(err.Error(), "test-key-123") {
		t.Fatalf("API key leaked into error: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Errorf("expected redaction marker in %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("requests = %d, want 1 (auth errors never retry)", n)
	}
}

func TestBadRequestNoRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid schema for tools[0]"}}`)
	}))
	t.Cleanup(srv.Close)
	cl := testClient(srv.URL)
	_, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, nil)
	if !IsBadRequest(err) {
		t.Fatalf("err = %v, want bad-request APIError", err)
	}
	if !strings.Contains(err.Error(), "invalid schema for tools[0]") {
		t.Errorf("server message missing: %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("requests = %d, want 1", n)
	}
}

func TestEnableThinkingDegrade(t *testing.T) {
	var hits atomic.Int32
	var secondBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if n == 1 {
			var b map[string]any
			_ = json.Unmarshal(raw, &b)
			if v, ok := b["enable_thinking"]; !ok || v != false {
				t.Errorf("first request enable_thinking = %v", v)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"unknown field enable_thinking"}}`)
			return
		}
		_ = json.Unmarshal(raw, &secondBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, reasoningReplay)
	}))
	t.Cleanup(srv.Close)
	cl := testClient(srv.URL)
	resp, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "答案" {
		t.Errorf("content = %q", resp.Content)
	}
	if _, ok := secondBody["enable_thinking"]; ok {
		t.Errorf("degraded request still carries enable_thinking: %v", secondBody)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}

func TestReasoningEffortDegrade(t *testing.T) {
	var hits atomic.Int32
	var secondBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if n == 1 {
			var b map[string]any
			_ = json.Unmarshal(raw, &b)
			if v, ok := b["reasoning_effort"]; !ok || v != "none" {
				t.Errorf("first request reasoning_effort = %v", v)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"unknown field reasoning_effort"}}`)
			return
		}
		_ = json.Unmarshal(raw, &secondBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, reasoningReplay)
	}))
	t.Cleanup(srv.Close)
	cl := testClient(srv.URL)
	resp, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "答案" {
		t.Errorf("content = %q", resp.Content)
	}
	if _, ok := secondBody["reasoning_effort"]; ok {
		t.Errorf("degraded request still carries reasoning_effort: %v", secondBody)
	}
	if v, ok := secondBody["enable_thinking"]; !ok || v != false {
		t.Errorf("degraded request lost enable_thinking: %v", secondBody)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}

func TestRetry429(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, reasoningReplay)
	}))
	t.Cleanup(srv.Close)
	cl := testClient(srv.URL)
	if _, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}

func TestFirstByteTimeout(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, reasoningReplay)
	}))
	t.Cleanup(srv.Close)
	cl := New(Config{BaseURL: srv.URL, APIKey: "k", Model: "m",
		RoundTimeout: 5 * time.Second, FirstByteTimeout: 100 * time.Millisecond})
	_, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "first byte timeout") {
		t.Fatalf("err = %v, want first byte timeout", err)
	}
	if n := hits.Load(); n != 3 {
		t.Errorf("requests = %d, want 3 (initial + 2 retries)", n)
	}
}

func TestCtxCancelReturnsCtxErr(t *testing.T) {
	srv := replayServer(t, toolReplay, nil)
	cl := testClient(srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := cl.Chat(ctx, core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestRequestShapeAndVisionRouting(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key-123" {
			t.Errorf("auth header = %q", got)
		}
		var b map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &b)
		bodies = append(bodies, b)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, reasoningReplay)
	}))
	t.Cleanup(srv.Close)
	cl := testClient(srv.URL)

	img := core.Image{MIME: "image/png", Data: []byte("fakepng")}
	req := core.ChatRequest{
		Messages: []core.Message{
			{Role: "system", Content: "rules"},
			{Role: "user", Content: "看图", Images: []core.Image{img}},
			{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "c1", Name: "shell", Arguments: `{"command":"ls"}`}}},
			{Role: "tool", ToolCallID: "c1", Content: "a.go"},
		},
		Tools:       []core.FuncSchema{{Name: "shell", Description: "run", Parameters: map[string]any{"type": "object"}}},
		MaxTokens:   512,
		Temperature: 0.2,
	}
	if _, err := cl.Chat(context.Background(), req, nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	b := bodies[0]
	if b["model"] != "qwen3-vl-plus" {
		t.Errorf("images must route to vision model, got %v", b["model"])
	}
	if b["stream"] != true {
		t.Errorf("stream = %v", b["stream"])
	}
	so, _ := b["stream_options"].(map[string]any)
	if so == nil || so["include_usage"] != true {
		t.Errorf("stream_options = %v", b["stream_options"])
	}
	if b["tool_choice"] != "auto" || b["parallel_tool_calls"] != false {
		t.Errorf("tool_choice/parallel = %v / %v", b["tool_choice"], b["parallel_tool_calls"])
	}
	if v, ok := b["enable_thinking"]; !ok || v != false {
		t.Errorf("enable_thinking = %v", v)
	}
	if v, ok := b["reasoning_effort"]; !ok || v != "none" {
		t.Errorf("reasoning_effort = %v", v)
	}
	if b["temperature"] != 0.2 || b["max_tokens"] != float64(512) {
		t.Errorf("temperature/max_tokens = %v / %v", b["temperature"], b["max_tokens"])
	}
	if _, ok := b["stop"]; ok {
		t.Errorf("stop must not be set")
	}
	tools, _ := b["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v", b["tools"])
	}
	tool := tools[0].(map[string]any)
	fn := tool["function"].(map[string]any)
	if tool["type"] != "function" || fn["name"] != "shell" || fn["description"] != "run" {
		t.Errorf("tool shape = %v", tool)
	}
	msgs, _ := b["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("messages = %v", b["messages"])
	}
	m0 := msgs[0].(map[string]any)
	if m0["content"] != "rules" {
		t.Errorf("system content = %v", m0["content"])
	}
	m1 := msgs[1].(map[string]any)
	parts, ok := m1["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("vision content = %v", m1["content"])
	}
	p0, p1 := parts[0].(map[string]any), parts[1].(map[string]any)
	if p0["type"] != "text" || p0["text"] != "看图" {
		t.Errorf("text part = %v", p0)
	}
	iu := p1["image_url"].(map[string]any)
	if p1["type"] != "image_url" || iu["url"] != "data:image/png;base64,ZmFrZXBuZw==" {
		t.Errorf("image part = %v", p1)
	}
	m2 := msgs[2].(map[string]any)
	tcs, _ := m2["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("assistant tool_calls = %v", m2)
	}
	tc := tcs[0].(map[string]any)
	tcf := tc["function"].(map[string]any)
	if tc["id"] != "c1" || tc["type"] != "function" || tcf["name"] != "shell" || tcf["arguments"] != `{"command":"ls"}` {
		t.Errorf("tool_call shape = %v", tc)
	}
	m3 := msgs[3].(map[string]any)
	if m3["role"] != "tool" || m3["tool_call_id"] != "c1" || m3["content"] != "a.go" {
		t.Errorf("tool message = %v", m3)
	}

	// req.Model override wins over vision routing; req.Vision forces vision.
	req2 := core.ChatRequest{Messages: req.Messages, Model: "my-model", Vision: true}
	if _, err := cl.Chat(context.Background(), req2, nil); err != nil {
		t.Fatalf("Chat override: %v", err)
	}
	if bodies[1]["model"] != "my-model" {
		t.Errorf("override model = %v", bodies[1]["model"])
	}
	req3 := core.ChatRequest{Messages: []core.Message{{Role: "user", Content: "hi"}}, Vision: true}
	if _, err := cl.Chat(context.Background(), req3, nil); err != nil {
		t.Fatalf("Chat vision: %v", err)
	}
	if bodies[2]["model"] != "qwen3-vl-plus" {
		t.Errorf("vision flag model = %v", bodies[2]["model"])
	}
	// No tools -> field omitted entirely.
	if _, ok := bodies[2]["tools"]; ok {
		t.Errorf("empty tools must be omitted, got %v", bodies[2]["tools"])
	}
}

func TestVisionModelMissingError(t *testing.T) {
	cl := New(Config{BaseURL: "http://127.0.0.1:0", APIKey: "k", Model: "m"})
	_, err := cl.Chat(context.Background(), core.ChatRequest{
		Messages: []core.Message{{Role: "user", Content: "看图", Images: []core.Image{{MIME: "image/png", Data: []byte("x")}}}},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "vision_name") {
		t.Fatalf("err = %v, want vision_name configuration hint", err)
	}
}

func TestCost(t *testing.T) {
	cl := New(Config{})
	// Pin the builtin table so a developer's ~/.wen/pricing.toml cannot
	// affect this test.
	cl.pricingOnce.once.Do(func() {
		cl.pricingOnce.table = map[string]price{}
		for k, v := range builtinPricing {
			cl.pricingOnce.table[k] = v
		}
	})
	if _, ok := cl.Cost("no-such-model", core.Usage{PromptTokens: 100}); ok {
		t.Errorf("unknown model must return (0,false)")
	}
	// 500 full input + 500 cached + 1000 output on qwen-flash.
	got, ok := cl.Cost("qwen-flash", core.Usage{PromptTokens: 1000, CompletionTokens: 1000, CachedTokens: 500})
	want := 500*0.00015/1000 + 500*0.00003/1000 + 1000*0.0015/1000
	if !ok || fmt.Sprintf("%.10f", got) != fmt.Sprintf("%.10f", want) {
		t.Errorf("cost = %v (%v), want %v", got, ok, want)
	}
	got, ok = cl.Cost("qwen3-vl-plus", core.Usage{PromptTokens: 1000, CompletionTokens: 1000})
	if !ok || fmt.Sprintf("%.10f", got) != fmt.Sprintf("%.10f", 0.0008+0.002) {
		t.Errorf("vl cost = %v (%v)", got, ok)
	}
}

func TestPricingFileMerge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pricing.toml")
	content := "[models.qwen-flash]\ninput = 0.5\n\n[models.custom-model]\ninput = 0.1\noutput = 0.2\ncached = 0.05\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	table := map[string]price{}
	for k, v := range builtinPricing {
		table[k] = v
	}
	mergePricingFile(table, path)
	if p := table["qwen-flash"]; p.input != 0.5 || p.output != 0.0015 || p.cached != 0.00003 {
		t.Errorf("override must keep unset builtin fields: %+v", p)
	}
	if p := table["custom-model"]; p.input != 0.1 || p.output != 0.2 || p.cached != 0.05 {
		t.Errorf("appended model = %+v", p)
	}
	// Missing file is silent.
	mergePricingFile(table, filepath.Join(dir, "absent.toml"))
}
