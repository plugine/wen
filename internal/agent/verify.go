package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"wen/internal/core"
	"wen/internal/session"
)

// llmVerify is the optional verify layer (config [verify] mode="llm",
// default off — design-fast.md §5.3): one cheap independent request.
// Returns pass, issue, repair. On any error it degrades to pass=true
// (verification must not break the task).
func llmVerify(ctx context.Context, d Deps, goal string, actions []session.Action, answer string) (bool, string, string) {
	var b strings.Builder
	fmt.Fprintf(&b, "任务目标: %s\n动作清单:\n", goal)
	for i, a := range actions {
		if i >= 12 {
			fmt.Fprintf(&b, "…(共%d步)\n", len(actions))
			break
		}
		cmd := a.Command
		if len(cmd) > 120 {
			cmd = cmd[:120] + "…"
		}
		ok := "ok"
		if !a.OK {
			ok = "FAIL"
		}
		fmt.Fprintf(&b, "- %s %s [%s] → %s\n", a.Tool, cmd, ok, a.Result)
	}
	fmt.Fprintf(&b, "最终答案:\n%s\n", answer)
	body := b.String()
	if len(body) > 2400 {
		body = body[:2400] + "…"
	}

	vctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req := core.ChatRequest{
		Messages: []core.Message{
			{Role: "system", Content: `你是执行结果验证器。判断动作是否达成任务目标、改动是否被验证。只输出 JSON：{"pass":bool,"issue":"问题(无则空)","repair":"给执行Agent的一句修复指令(无则空)"}。宽松判断：目标基本达成即 pass=true。`},
			{Role: "user", Content: body},
		},
		ToolChoice:  "none",
		MaxTokens:   120,
		Temperature: 0,
	}
	resp, err := d.LLM.Chat(vctx, req, nil)
	if err != nil {
		d.Rec.Event("verify_gate", map[string]any{"layer": "llm", "error": err.Error()})
		return true, "", ""
	}
	txt := strings.TrimSpace(resp.Content)
	txt = strings.TrimPrefix(txt, "```json")
	txt = strings.TrimPrefix(txt, "```")
	txt = strings.TrimSuffix(txt, "```")
	if i := strings.Index(txt, "{"); i >= 0 {
		if j := strings.LastIndex(txt, "}"); j > i {
			txt = txt[i : j+1]
		}
	}
	var v struct {
		Pass   bool   `json:"pass"`
		Issue  string `json:"issue"`
		Repair string `json:"repair"`
	}
	if err := json.Unmarshal([]byte(txt), &v); err != nil {
		return true, "", ""
	}
	return v.Pass, v.Issue, v.Repair
}