package llm

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"wen/internal/core"
)

var (
	bearerRe = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-+/=]+`)
	skRe     = regexp.MustCompile(`sk-[A-Za-z0-9_\-]{8,}`)
)

func base64Encode(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// sseChunk is one streamed chat.completion.chunk. Choices may be empty
// (the final usage-only chunk); every field must be treated as optional.
type sseChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

type toolAgg struct {
	id   string
	name string
	args strings.Builder
}

type streamState struct {
	content         strings.Builder
	reasoning       strings.Builder
	tools           map[int]*toolAgg
	finish          string
	usage           core.Usage
	model           string
	firstToken      time.Time
	sawToolFragment bool
}

// parseSSE reads the event stream line by line. It ignores blank lines and
// ":" comment/heartbeat lines, stops at "data: [DONE]", tolerates chunks
// with empty choices, and never indexes choices blindly. A parse error on
// a single chunk is skipped (robustness against stray frames); read errors
// are returned to the caller for retry classification.
func parseSSE(r io.Reader, start time.Time, onEvent func(core.StreamEvent)) (*streamState, error) {
	st := &streamState{tools: make(map[int]*toolAgg)}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 8<<20) // tool arguments can be large
	done := false
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue // event:/id:/retry: fields are irrelevant here
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			done = true
			break
		}
		var chunk sseChunk
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if chunk.Model != "" {
			st.model = chunk.Model
		}
		if chunk.Usage != nil {
			st.usage = core.Usage{
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
				CachedTokens:     chunk.Usage.PromptTokensDetails.CachedTokens,
			}
		}
		for i := range chunk.Choices {
			ch := &chunk.Choices[i]
			if ch.FinishReason != "" {
				st.finish = ch.FinishReason
			}
			d := &ch.Delta
			valid := d.Content != "" || d.ReasoningContent != "" || len(d.ToolCalls) > 0
			if valid && st.firstToken.IsZero() {
				st.firstToken = time.Now()
			}
			if d.Content != "" {
				st.content.WriteString(d.Content)
				onEvent(core.StreamEvent{ContentDelta: d.Content})
			}
			// reasoning_content: accumulate for audit only — never echoed
			// through onEvent, never displayed, never fed back.
			if d.ReasoningContent != "" {
				st.reasoning.WriteString(d.ReasoningContent)
			}
			if len(d.ToolCalls) > 0 {
				st.sawToolFragment = true
			}
			for j := range d.ToolCalls {
				tc := &d.ToolCalls[j]
				agg := st.tools[tc.Index]
				if agg == nil {
					agg = &toolAgg{}
					st.tools[tc.Index] = agg
				}
				if tc.ID != "" && agg.id == "" {
					agg.id = tc.ID
				}
				firstName := ""
				if tc.Function.Name != "" && agg.name == "" {
					agg.name = tc.Function.Name
					firstName = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					agg.args.WriteString(tc.Function.Arguments)
				}
				if tc.ID != "" || tc.Function.Name != "" || tc.Function.Arguments != "" {
					onEvent(core.StreamEvent{
						ToolIndex:     tc.Index,
						ToolName:      firstName, // only on the first fragment
						ToolArgsDelta: tc.Function.Arguments,
					})
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return st, err
	}
	if !done {
		// EOF without [DONE]. Accept a cleanly finished stream (some
		// gateways close right after the final chunk); otherwise report
		// an interruption so the caller can retry or flag partial tools.
		if st.finish == "" {
			return st, errors.New("stream closed before [DONE]")
		}
	}
	return st, nil
}

// response materializes the aggregated stream into a core.ChatResponse.
func (st *streamState) response(fallbackModel string, start time.Time) core.ChatResponse {
	resp := core.ChatResponse{
		Content:      st.content.String(),
		Reasoning:    st.reasoning.String(),
		FinishReason: st.finish,
		Usage:        st.usage,
		Model:        st.model,
		DurationMS:   time.Since(start).Milliseconds(),
	}
	if resp.Model == "" {
		resp.Model = fallbackModel
	}
	if !st.firstToken.IsZero() {
		resp.FirstTokenMS = st.firstToken.Sub(start).Milliseconds()
	}
	if len(st.tools) > 0 {
		idxs := make([]int, 0, len(st.tools))
		for i := range st.tools {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		for _, i := range idxs {
			agg := st.tools[i]
			resp.ToolCalls = append(resp.ToolCalls, core.ToolCall{
				ID:        agg.id,
				Name:      agg.name,
				Arguments: strings.TrimSpace(agg.args.String()),
			})
		}
	}
	return resp
}
