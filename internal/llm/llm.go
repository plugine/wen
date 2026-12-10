// Package llm implements the OpenAI-compatible streaming model client for
// wen (design.md §4.2). It speaks {base_url}/chat/completions with SSE,
// aggregates fragmented tool_calls, tracks usage, routes vision requests,
// retries transient failures and computes local cost estimates.
//
// Security: the API key never appears in any error text, log line or
// returned message. All server-provided error text is redacted before it
// leaves this package.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"wen/internal/core"
)

// Config configures the client. Zero durations fall back to the design
// defaults (30s round, 8s first byte).
type Config struct {
	BaseURL, APIKey, Model, VisionModel string
	RoundTimeout     time.Duration // default 30s
	FirstByteTimeout time.Duration // default 8s
}

// Client is a streaming OpenAI-compatible chat client. It is safe for
// concurrent use; the underlying http.Client and connection pool are shared
// between PreConnect, Chat and Models.
type Client struct {
	cfg Config
	hc  *http.Client

	pricingOnce pricingOnce
}

// compile-time contract check
var _ core.LLMClient = (*Client)(nil)

// New builds a client with a shared keep-alive transport (HTTP/2 enabled,
// MaxIdleConnsPerHost=4). No overall http.Client.Timeout is set: deadlines
// are managed per round and per first byte inside Chat.
func New(c Config) *Client {
	if c.RoundTimeout <= 0 {
		c.RoundTimeout = 30 * time.Second
	}
	if c.FirstByteTimeout <= 0 {
		c.FirstByteTimeout = 8 * time.Second
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &Client{cfg: c, hc: &http.Client{Transport: tr}}
}

// PreConnect warms the connection pool in the background: a tiny GET
// {base}/models with a 2s timeout. Failures are silent by design.
func (cl *Client) PreConnect(ctx context.Context) {
	go func() {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, cl.cfg.BaseURL+"/models", nil)
		if err != nil {
			return
		}
		cl.auth(req)
		resp, err := cl.hc.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	}()
}

func (cl *Client) auth(req *http.Request) {
	if cl.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cl.cfg.APIKey)
	}
}

// APIError is a non-2xx response from the server. Message is the server
// error text, redacted so it can never contain credentials.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("llm: api error (status %d): %s", e.Status, e.Message)
}

// IsAuth reports whether err is a 401/403 API error (check the key).
func IsAuth(err error) bool {
	var e *APIError
	return errors.As(err, &e) && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden)
}

// IsBadRequest reports whether err is a 400 API error (schema/parameter
// problem; not retryable).
func IsBadRequest(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusBadRequest
}

// ErrPartialStream marks a stream that broke after at least one tool_call
// fragment had been produced. The round must not be retried blindly; the
// wrapped cause is available via errors.Is/As.
var ErrPartialStream = errors.New("stream broke after partial tool_calls")

const maxRetries = 2 // exponential backoff 200ms / 600ms + jitter

// Chat implements core.LLMClient: one streaming round with retries.
func (cl *Client) Chat(ctx context.Context, req core.ChatRequest, onEvent func(core.StreamEvent)) (core.ChatResponse, error) {
	start := time.Now()
	if onEvent == nil {
		onEvent = func(core.StreamEvent) {}
	}

	model, err := cl.routeModel(req)
	if err != nil {
		return core.ChatResponse{}, err
	}
	body := buildBody(model, req)

	roundCtx, cancelRound := context.WithTimeout(ctx, cl.cfg.RoundTimeout)
	defer cancelRound()

	retries := 0
	thinkingDropped := false
	reasoningDropped := false
	for {
		resp, err := cl.attempt(roundCtx, body, start, onEvent)
		if err == nil {
			resp.DurationMS = time.Since(start).Milliseconds()
			return resp, nil
		}
		// Parent cancellation wins over everything: return ctx.Err().
		if ctx.Err() != nil {
			return core.ChatResponse{}, ctx.Err()
		}
		if roundCtx.Err() != nil {
			return core.ChatResponse{}, fmt.Errorf("llm: round timeout after %s: %w", cl.cfg.RoundTimeout, context.DeadlineExceeded)
		}
		// One-shot degrade: server rejects the top-level enable_thinking
		// or reasoning_effort field -> drop it and retry immediately (does
		// not consume the transient-retry budget).
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusBadRequest {
			msg := strings.ToLower(ae.Message)
			if !thinkingDropped && body.EnableThinking != nil &&
				strings.Contains(msg, "enable_thinking") {
				thinkingDropped = true
				body.EnableThinking = nil
				continue
			}
			if !reasoningDropped && body.ReasoningEffort != "" &&
				strings.Contains(msg, "reasoning_effort") {
				reasoningDropped = true
				body.ReasoningEffort = ""
				continue
			}
		}
		// Partial tool_calls already streamed: never retry the round.
		if errors.Is(err, ErrPartialStream) {
			return resp, err
		}
		retryable := true
		if errors.As(err, &ae) {
			retryable = ae.Status == http.StatusTooManyRequests || ae.Status >= 500
		}
		if !retryable || retries >= maxRetries {
			return core.ChatResponse{}, err
		}
		retries++
		base := 200 * time.Millisecond
		if retries == 2 {
			base = 600 * time.Millisecond
		}
		backoff := base + time.Duration(rand.Int64N(int64(base/2)))
		select {
		case <-ctx.Done():
			return core.ChatResponse{}, ctx.Err()
		case <-roundCtx.Done():
			return core.ChatResponse{}, fmt.Errorf("llm: round timeout after %s: %w", cl.cfg.RoundTimeout, context.DeadlineExceeded)
		case <-time.After(backoff):
		}
	}
}

// routeModel picks the model: explicit override > vision routing > default.
func (cl *Client) routeModel(req core.ChatRequest) (string, error) {
	if req.Model != "" {
		return req.Model, nil
	}
	needVision := req.Vision
	for _, m := range req.Messages {
		if len(m.Images) > 0 {
			needVision = true
			break
		}
	}
	if needVision {
		if cl.cfg.VisionModel == "" {
			return "", errors.New("llm: request contains images but no vision model is configured; set vision_name in ~/.wen/config.toml (e.g. vision_name = \"accounts/fireworks/models/deepseek-v4p1-flash\")")
		}
		return cl.cfg.VisionModel, nil
	}
	return cl.cfg.Model, nil
}

// Models lists model ids from GET /models (used by wen doctor).
func (cl *Client) Models(ctx context.Context) ([]string, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, cl.cfg.BaseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	cl.auth(req)
	resp, err := cl.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("llm: list models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, cl.apiError(resp)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("llm: decode models: %w", err)
	}
	ids := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// ---------------------------------------------------------------------------
// request wire format
// ---------------------------------------------------------------------------

type chatBody struct {
	Model             string         `json:"model"`
	Messages          []wireMessage  `json:"messages"`
	Stream            bool           `json:"stream"`
	StreamOptions     *streamOptions `json:"stream_options,omitempty"`
	Tools             []wireTool     `json:"tools,omitempty"`
	ToolChoice        string         `json:"tool_choice"`
	ParallelToolCalls bool           `json:"parallel_tool_calls"`
	Temperature       float64        `json:"temperature"`
	MaxTokens         int            `json:"max_tokens,omitempty"`
	EnableThinking    *bool          `json:"enable_thinking,omitempty"`
	ReasoningEffort   string         `json:"reasoning_effort,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireTool struct {
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"` // string | []contentPart | null
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function wireFuncCall `json:"function"`
}

type wireFuncCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

func buildBody(model string, req core.ChatRequest) *chatBody {
	falseVal := false
	b := &chatBody{
		Model:             model,
		Messages:          make([]wireMessage, 0, len(req.Messages)),
		Stream:            true,
		StreamOptions:     &streamOptions{IncludeUsage: true},
		ToolChoice:        req.ToolChoice,
		ParallelToolCalls: false,
		Temperature:       req.Temperature,
		MaxTokens:         req.MaxTokens,
		EnableThinking:    &falseVal,
		// Fireworks (and other OpenAI-style hosts) ignore enable_thinking;
		// reasoning_effort="none" is what actually disables thinking there.
		ReasoningEffort: "none",
	}
	if b.ToolChoice == "" {
		b.ToolChoice = "auto"
	}
	for _, t := range req.Tools {
		b.Tools = append(b.Tools, wireTool{
			Type: "function",
			Function: wireFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}
	for _, m := range req.Messages {
		b.Messages = append(b.Messages, wireMessageOf(m))
	}
	return b
}

func wireMessageOf(m core.Message) wireMessage {
	w := wireMessage{Role: m.Role, ToolCallID: m.ToolCallID}
	switch {
	case m.Role == "user" && len(m.Images) > 0:
		parts := make([]contentPart, 0, len(m.Images)+1)
		if m.Content != "" {
			parts = append(parts, contentPart{Type: "text", Text: m.Content})
		}
		for _, img := range m.Images {
			parts = append(parts, contentPart{
				Type:     "image_url",
				ImageURL: &imageURL{URL: "data:" + img.MIME + ";base64," + base64Encode(img.Data)},
			})
		}
		w.Content = parts
	case len(m.ToolCalls) > 0:
		w.Content = m.Content // may be empty; assistant content is nullable
		for _, tc := range m.ToolCalls {
			w.ToolCalls = append(w.ToolCalls, wireToolCall{
				ID:       tc.ID,
				Type:     "function",
				Function: wireFuncCall{Name: tc.Name, Arguments: tc.Arguments},
			})
		}
	default:
		w.Content = m.Content
	}
	return w
}

// ---------------------------------------------------------------------------
// one HTTP attempt
// ---------------------------------------------------------------------------

func (cl *Client) attempt(roundCtx context.Context, body *chatBody, start time.Time, onEvent func(core.StreamEvent)) (core.ChatResponse, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return core.ChatResponse{}, fmt.Errorf("llm: encode request: %w", err)
	}
	actx, cancel := context.WithCancel(roundCtx)
	defer cancel()

	var fbExpired atomic.Bool
	timer := time.AfterFunc(cl.cfg.FirstByteTimeout, func() {
		fbExpired.Store(true)
		cancel()
	})
	defer timer.Stop()

	httpReq, err := http.NewRequestWithContext(actx, http.MethodPost, cl.cfg.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return core.ChatResponse{}, fmt.Errorf("llm: build request: %w", err)
	}
	cl.auth(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")

	httpResp, err := cl.hc.Do(httpReq)
	if err != nil {
		if fbExpired.Load() {
			return core.ChatResponse{}, fmt.Errorf("llm: first byte timeout (%s)", cl.cfg.FirstByteTimeout)
		}
		// Connection-level failure; redact defensively (url.Error text).
		return core.ChatResponse{}, errors.New(cl.redact(err.Error()))
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		return core.ChatResponse{}, cl.apiError(httpResp)
	}

	fbr := &firstByteReader{r: httpResp.Body, stop: timer.Stop}
	st, parseErr := parseSSE(fbr, start, onEvent)
	resp := st.response(body.Model, start)

	// Drain a little so the keep-alive connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(httpResp.Body, 4<<10))

	if parseErr != nil {
		if fbExpired.Load() {
			return resp, fmt.Errorf("llm: first byte timeout (%s)", cl.cfg.FirstByteTimeout)
		}
		if st.sawToolFragment {
			return resp, fmt.Errorf("%w: %s", ErrPartialStream, cl.redact(parseErr.Error()))
		}
		return resp, fmt.Errorf("llm: stream interrupted: %s", cl.redact(parseErr.Error()))
	}
	return resp, nil
}

// firstByteReader stops the first-byte timer as soon as any body byte
// arrives (the server started streaming).
type firstByteReader struct {
	r    io.Reader
	stop func() bool
}

func (f *firstByteReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if n > 0 {
		f.stop()
	}
	return n, err
}

// apiError builds a redacted APIError from a non-2xx response body.
func (cl *Client) apiError(resp *http.Response) *APIError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	msg := strings.TrimSpace(string(raw))
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil {
		if e.Error.Message != "" {
			msg = e.Error.Message
		} else if e.Message != "" {
			msg = e.Message
		}
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &APIError{Status: resp.StatusCode, Message: cl.redact(msg)}
}

// redact removes credentials from any text that may leave the package.
func (cl *Client) redact(s string) string {
	if cl.cfg.APIKey != "" {
		s = strings.ReplaceAll(s, cl.cfg.APIKey, "***")
	}
	// Defense in depth: bearer tokens and sk- style keys, even if the
	// configured key differs from what a server echoes back.
	s = bearerRe.ReplaceAllString(s, "Bearer ***")
	s = skRe.ReplaceAllString(s, "sk-***")
	return s
}
