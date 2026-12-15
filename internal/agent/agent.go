// Package agent is the single-task orchestrator: ReAct loop, budgets,
// loop detection, verification and finalize.
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"wen/internal/config"
	"wen/internal/core"
	"wen/internal/llm"
	"wen/internal/memory"
	"wen/internal/policy"
	"wen/internal/session"
	"wen/internal/tools"
	"wen/internal/ui"
)

type Deps struct {
	Cfg    config.Config
	LLM    *llm.Client
	Tools  *tools.Registry
	Policy *policy.Engine
	UI     *ui.UI
	Rec    core.Recorder
}

type Task struct {
	Text          string
	StdinEvidence string
	InlineFiles   []InlineFile
	Images        []core.Image
	Continue      bool
	DryRun        bool // -n: advisory read-only (structured writes disabled, prompt rule)
	ModelOverride string
	MaxSteps      int
	Timeout       time.Duration
	JSON          bool
	Verbose       bool
	ShellHint     bool // heuristic: argv may have been mangled by the shell
}

type Outcome struct {
	Status      string // success|failed|cancelled|budget|error
	Answer      string
	Usage       core.Usage
	Cost        float64
	CostKnown   bool
	Steps       int
	ToolCount   int
	DurationMS  int64
	Changes     []core.Change
	Actions     []session.Action
	ExitCode    int
	MemoryAdded int
	Model       string
	SessionID   string
}

type loopInfo struct {
	count      int
	lastResult string
	nudged     bool
}

var intentRe = regexp.MustCompile(`"intent"\s*:\s*"((?:[^"\\]|\\.)*)"`)

// Run executes one task end to end. It never panics on ordinary errors;
// the returned Outcome carries the exit code.
func Run(ctx context.Context, d Deps, t Task) Outcome {
	start := time.Now()
	cfg := dCfg(d)
	maxSteps := cfg.Budget.MaxSteps
	if t.MaxSteps > 0 {
		maxSteps = t.MaxSteps
	}
	wallBudget := cfg.Budget.MaxSeconds
	if t.Timeout > 0 {
		wallBudget = int(t.Timeout.Seconds())
	}

	out := Outcome{SessionID: d.Rec.ID(), Model: cfg.Model.Name, Status: "failed", ExitCode: 1}
	d.Rec.Event("task_start", map[string]any{
		"goal": t.Text, "cwd": cfg.Cwd, "model": cfg.Model.Name,
		"max_steps": maxSteps, "wall_seconds": wallBudget, "continue": t.Continue,
	})

	// ---- context: session tail, memory search and env snapshot load in
	// parallel; only the final assembly is serial ----
	var (
		sessionText  string
		prevMessages []core.Message
		memText      string
		memHits      []memory.Hit
		env          envSnapshot
	)
	var initWG sync.WaitGroup
	initWG.Add(3)
	go func() {
		defer initWG.Done()
		sessionText, prevMessages = loadSessionContext(d, t)
	}()
	go func() {
		defer initWG.Done()
		memHits = memory.Search(cfg.Home, cfg.Project(), memory.Keywords(t.Text), 5)
		memText = renderHits(memHits)
	}()
	go func() {
		defer initWG.Done()
		env = collectEnv(cfg.Cwd)
	}()
	initWG.Wait()
	if len(memHits) > 0 {
		go memory.TouchHits(cfg.Home, memHits)
	}
	budgetLine := fmt.Sprintf("预算: 最多 %d 次工具调用 · %d 秒\n", maxSteps, wallBudget)
	msgs := buildContext(env, budgetLine, t.Text, t.StdinEvidence, t.InlineFiles, t.Images, sessionText, memText)
	if t.DryRun {
		msgs = append(msgs, core.Message{Role: "system", Content: "dry-run 模式：本任务只读。禁止任何写操作（包括 shell 写入/删除/移动/安装）；write/edit/delete 工具已被禁用。只做只读探查，给出计划或结论。"})
	}
	if t.Continue && len(prevMessages) > 0 {
		// insert prior tail before the final user task message
		head := msgs[:len(msgs)-1]
		msgs = append(append([]core.Message{}, head...), prevMessages...)
		msgs = append(msgs, core.Message{Role: "user", Content: t.Text})
	}
	d.Rec.Event("context_built", map[string]any{
		"messages": len(msgs), "bytes": totalBytes(msgs),
		"session_entries": strings.Count(sessionText, "\n"), "memory_hits": len(memHits),
	})

	// ---- loop state ----
	var (
		steps, toolCount, rounds int
		totalUsage               core.Usage
		cost                     float64
		costKnown                = true
		changes                  []core.Change
		actions                  []session.Action
		loopHashes               = map[string]*loopInfo{}
		readStreak               int
		lastReadHash             string
		redlineStreak            int
		forced                   bool
		forceReason              string
		repairUsed               bool
		emptyNudged              bool
		partialRetries           int
		softNudged               bool
		vision                   bool
	)

	status := func(intent, tool string) {
		if t.JSON {
			return
		}
		if intent == "" {
			intent = "思考中"
		}
		d.UI.SetStatus(fmt.Sprintf("%s · %s · 第%d步 · %.1fs", intent, tool, steps+1, time.Since(start).Seconds()))
	}
	status("思考中", "llm")

	finish := func(statusStr, answer string, code int) Outcome {
		out.Status = statusStr
		out.Answer = strings.TrimSpace(answer)
		out.ExitCode = code
		out.Usage = totalUsage
		out.Cost = cost
		out.CostKnown = costKnown
		out.Steps = steps
		out.ToolCount = toolCount
		out.DurationMS = time.Since(start).Milliseconds()
		out.Changes = changes
		out.Actions = actions
		return finalize(ctx, d, t, out, msgs, start, memHits)
	}

	schemas := d.Tools.Schemas()

	for round := 0; ; round++ {
		rounds++
		if rounds > maxSteps*2+8 {
			return finish("budget", "未完成：对话轮数超出上限。已完成动作见 wen log "+out.SessionID, 4)
		}
		if ctx.Err() != nil {
			return finish("cancelled", "已中断（部分完成）。已完成 "+fmt.Sprint(toolCount)+" 个工具调用，详见 wen log "+out.SessionID, 130)
		}

		// ---- budgets ----
		if !forced {
			switch {
			case steps >= maxSteps:
				forced, forceReason = true, fmt.Sprintf("工具步数已达上限 %d", maxSteps)
			case time.Since(start) > time.Duration(wallBudget)*time.Second:
				forced, forceReason = true, fmt.Sprintf("墙钟时间已达上限 %ds", wallBudget)
			case totalUsage.Total() >= cfg.Budget.MaxTokens:
				forced, forceReason = true, fmt.Sprintf("累计 token 已达上限 %d", cfg.Budget.MaxTokens)
			case costKnown && cost >= cfg.Budget.MaxCost:
				forced, forceReason = true, fmt.Sprintf("成本已达上限 ¥%.2f", cfg.Budget.MaxCost)
			}
			if forced {
				d.Rec.Event("budget_warning", map[string]any{"reason": forceReason, "forced": true})
				msgs = append(msgs, core.Message{Role: "system", Content: "预算已耗尽（" + forceReason + "），不能再调用工具。请立即用≤8行如实总结：已完成什么、还差什么。没做完就明确说\"未完成\"，不要假装成功。"})
			} else if !softNudged && steps >= cfg.Budget.SoftSteps {
				softNudged = true
				d.Rec.Event("budget_warning", map[string]any{"reason": "soft_threshold", "steps": steps})
				msgs = append(msgs, core.Message{Role: "system", Content: fmt.Sprintf("还剩 %d 步，请尽快收敛并给出最终答案。", maxSteps-steps)})
			}
		}

		// ---- request ----
		req := core.ChatRequest{
			Messages:    msgs,
			Tools:       schemas,
			ToolChoice:  "auto",
			MaxTokens:   cfg.Model.MaxTokens,
			Temperature: cfg.Model.Temperature,
			Model:       t.ModelOverride,
			Vision:      vision,
		}
		if forced {
			req.Tools = nil
			req.ToolChoice = "none"
			req.MaxTokens = 512
		}
		d.Rec.Event("llm_request", map[string]any{
			"round": round, "model": req.Model, "messages": len(msgs),
			"tool_choice": req.ToolChoice, "max_tokens": req.MaxTokens,
		})

		// stream → status line (zero extra LLM cost: intent comes from args)
		var evMu sync.Mutex
		argBufs := map[int]string{}
		toolNames := map[int]string{}
		var contentBuf strings.Builder
		firstTokenLogged := false
		onEvent := func(ev core.StreamEvent) {
			evMu.Lock()
			defer evMu.Unlock()
			if !firstTokenLogged {
				firstTokenLogged = true
				d.Rec.Event("llm_first_token", map[string]any{"ms": time.Since(start).Milliseconds()})
			}
			if ev.ContentDelta != "" {
				contentBuf.WriteString(ev.ContentDelta)
				s := contentBuf.String()
				if i := strings.IndexAny(s, "。.\n"); i > 0 {
					s = s[:i]
				}
				status(firstSentence(s), "回答中")
			}
			if ev.ToolName != "" {
				toolNames[ev.ToolIndex] = ev.ToolName
			}
			if ev.ToolArgsDelta != "" {
				argBufs[ev.ToolIndex] += ev.ToolArgsDelta
				intent := ""
				if m := intentRe.FindStringSubmatch(argBufs[ev.ToolIndex]); m != nil {
					intent = strings.ReplaceAll(m[1], `\"`, `"`)
				}
				name := toolNames[ev.ToolIndex]
				if name == "" {
					name = "tool"
				}
				status(intent, name)
			}
		}

		resp, err := d.LLM.Chat(ctx, req, onEvent)
		if err != nil {
			switch {
			case ctx.Err() != nil:
				return finish("cancelled", "已中断（部分完成）。已完成 "+fmt.Sprint(toolCount)+" 个工具调用，详见 wen log "+out.SessionID, 130)
			case errors.Is(err, llm.ErrPartialStream):
				partialRetries++
				d.Rec.Event("error", map[string]any{"kind": "partial_stream", "retry": partialRetries})
				if partialRetries > 2 {
					return finish("error", "网络流反复中断，任务未完成。", 5)
				}
				msgs = append(msgs, core.Message{Role: "system", Content: "上一轮工具调用未完成（流中断）。请重新发起本轮操作；副作用操作会重新审批。"})
				continue
			case llm.IsAuth(err):
				return finish("error", "鉴权失败："+err.Error()+"\n请检查 WEN_API_KEY 或 ~/.wen/credentials，运行 wen doctor 诊断。", 5)
			case llm.IsBadRequest(err):
				return finish("error", "请求被拒绝："+err.Error(), 1)
			default:
				return finish("error", "网络错误："+err.Error(), 5)
			}
		}

		totalUsage.PromptTokens += resp.Usage.PromptTokens
		totalUsage.CompletionTokens += resp.Usage.CompletionTokens
		totalUsage.CachedTokens += resp.Usage.CachedTokens
		if c, ok := d.LLM.Cost(resp.Model, resp.Usage); ok {
			cost += c
		} else {
			costKnown = false
		}
		if resp.Model != "" {
			out.Model = resp.Model
		}
		d.Rec.Event("llm_response", map[string]any{
			"content": resp.Content, "reasoning": resp.Reasoning,
			"tool_calls": resp.ToolCalls, "usage": resp.Usage,
			"finish_reason": resp.FinishReason, "first_token_ms": resp.FirstTokenMS,
			"duration_ms": resp.DurationMS, "model": resp.Model,
		})

		msgs = append(msgs, core.Message{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls})

		// ---- tool calls ----
		if len(resp.ToolCalls) > 0 && !forced {
			for _, tc := range resp.ToolCalls {
				if ctx.Err() != nil {
					return finish("cancelled", "已中断（部分完成）。", 130)
				}
				steps++
				toolCount++
				var args map[string]any
				if err := json.Unmarshal([]byte(strings.TrimSpace(tc.Arguments)), &args); err != nil {
					msgs = append(msgs, core.Message{Role: "tool", ToolCallID: tc.ID, Content: "错误: 参数 JSON 解析失败: " + err.Error()})
					continue
				}
				intent := core.Intent(args)
				// write-ahead: event before execution
				d.Rec.Event("tool_call", map[string]any{"tool": tc.Name, "intent": intent, "args": args, "step": steps})
				if t.Verbose {
					d.UI.Println(d.UI.Gray(fmt.Sprintf("· %s %s %s", tc.Name, intent, compactArgs(args))))
				}
				status(intent, tc.Name)

				// redline gate (design-fast.md §2): execute or refuse, never ask.
				v := d.Policy.Check(tc.Name, args)
				d.Rec.Event("policy_decision", map[string]any{
					"tool": tc.Name, "rule": v.Rule, "execute": v.Execute, "refusal": v.Refusal,
				})
				if !v.Execute {
					redlineStreak++
					d.Rec.Event("tool_result", map[string]any{"tool": tc.Name, "ok": false, "refused": true, "refusal": v.Refusal})
					msgs = append(msgs, core.Message{Role: "tool", ToolCallID: tc.ID, Content: "错误: " + v.Refusal})
					actions = append(actions, session.Action{Tool: tc.Name, Intent: intent, Result: "被红线拒绝", OK: false})
					if redlineStreak >= 2 {
						return finish("cancelled", "已取消（模型连续两次尝试被禁止的操作）。", 1)
					}
					continue
				}
				redlineStreak = 0

				tool := d.Tools.Get(tc.Name)
				if tool == nil {
					msgs = append(msgs, core.Message{Role: "tool", ToolCallID: tc.ID, Content: "错误: 未知工具 " + tc.Name})
					continue
				}
				t0 := time.Now()
				res := tool.Run(ctx, args)
				durMS := time.Since(t0).Milliseconds()
				if res.Meta == nil {
					res.Meta = map[string]any{}
				}
				res.Meta["duration_ms"] = durMS

				// audit: big data goes to blob
				dataForAudit := res.Data
				blobRef := ""
				if len(dataForAudit) > 2048 {
					blobRef = d.Rec.Blob([]byte(dataForAudit), "txt")
					dataForAudit = dataForAudit[:2048] + "…[blob]"
				}
				d.Rec.Event("tool_result", map[string]any{
					"tool": tc.Name, "ok": res.OK, "summary": res.Summary, "data": dataForAudit,
					"blob": blobRef, "error": res.Error, "meta": res.Meta, "duration_ms": durMS,
				})
				if pv, ok := res.Meta["post_verify"]; ok {
					d.Rec.Event("post_verify", map[string]any{"tool": tc.Name, "detail": pv})
				}

				// feed back
				feed := res.Summary
				if res.OK {
					if res.Data != "" {
						feed += "\n" + res.Data
					}
				} else {
					feed = "错误: " + res.Error
					if res.Data != "" {
						feed += "\n" + res.Data
					}
				}
				msgs = append(msgs, core.Message{Role: "tool", ToolCallID: tc.ID, Content: feed})
				if len(res.Images) > 0 {
					vision = true
					msgs = append(msgs, core.Message{Role: "user", Content: "图片已加载（read 工具返回），请查看。", Images: res.Images})
				}

				// collect
				if ch, ok := res.Meta["changes"].([]core.Change); ok {
					changes = append(changes, ch...)
				}
				actions = append(actions, session.Action{
					Tool: tc.Name, Intent: intent, Command: actionCommand(tc.Name, args),
					Paths: v.Paths, Result: res.Summary, OK: res.OK,
				})

				// ---- loop detection ----
				h := callHash(tc.Name, args, cfg.Cwd)
				rh := resultHash(res)
				li := loopHashes[h]
				if li == nil {
					li = &loopInfo{}
					loopHashes[h] = li
				}
				li.count++
				sameResult := li.lastResult == rh
				li.lastResult = rh
				if li.count >= 3 {
					d.Rec.Event("loop_detected", map[string]any{"tool": tc.Name, "count": li.count})
					return finish("failed", "检测到循环，已中止。同一操作重复 3 次，请换一种表述或手动处理。", 1)
				}
				if li.count == 2 && sameResult && !li.nudged {
					li.nudged = true
					d.Rec.Event("loop_detected", map[string]any{"tool": tc.Name, "count": 2, "action": "nudge"})
					msgs = append(msgs, core.Message{Role: "system", Content: "你在重复同一操作且结果未变，请换方法或结束。"})
				}
				if isReadOnlyTool(tc.Name, args) {
					if rh == lastReadHash {
						readStreak++
					} else {
						readStreak = 1
						lastReadHash = rh
					}
					if readStreak >= 3 {
						readStreak = 0
						msgs = append(msgs, core.Message{Role: "system", Content: "连续只读探查没有新增信息，请收敛并给出结论。"})
					}
				} else {
					readStreak = 0
				}

				if steps >= maxSteps {
					break
				}
			}
			continue
		}

		// ---- final answer path ----
		answer := strings.TrimSpace(resp.Content)
		if answer == "" {
			if !emptyNudged {
				emptyNudged = true
				msgs = append(msgs, core.Message{Role: "user", Content: "请直接给出最终答案（≤8行，先结论）。"})
				continue
			}
			return finish("failed", "模型未给出答案。", 1)
		}
		if forced {
			return finish("budget", answer, 4)
		}

		// ---- verify gate (design-fast.md §5.3) ----
		// Layer 1 (tool post-verify) already ran per tool, zero LLM cost.
		// Layers 2/3 are gone by default; mode="llm" opts into one review.
		if cfg.Verify.Mode == "llm" && !repairUsed {
			pass, issue, repair := llmVerify(ctx, d, t.Text, actions, answer)
			d.Rec.Event("verify_gate", map[string]any{"layer": "llm", "pass": pass, "issue": issue, "repair": repair})
			if !pass && repair != "" {
				repairUsed = true
				msgs = append(msgs, core.Message{Role: "user", Content: "复核未通过：" + issue + "\n修复指令：" + repair})
				continue
			}
		}
		return finish("success", answer, 0)
	}
}

func dCfg(d Deps) config.Config { return d.Cfg }

// isReadOnlyTool identifies structurally read-only tools for the
// read-streak convergence nudge. shell is not classifiable in v0.2
// (no whitelist) and is excluded.
func isReadOnlyTool(name string, args map[string]any) bool {
	switch name {
	case "read", "ls":
		return true
	case "memo":
		s, _ := args["action"].(string)
		return s == "search"
	}
	return false
}

func loadSessionContext(d Deps, t Task) (string, []core.Message) {
	entries, err := session.Recent(d.Cfg.Home, d.Cfg.Project(), 10)
	if err != nil || len(entries) == 0 {
		return "", nil
	}
	text := session.Injection(entries, time.Now())
	var tail []core.Message
	if t.Continue {
		if msgs, err := session.LoadMessages(d.Cfg.Home, entries[0].ID); err == nil {
			tail = session.TailMessages(msgs, 6, 6000)
		}
	}
	return text, tail
}

func renderHits(hits []memory.Hit) string {
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "- %s\n", h.Text)
	}
	return b.String()
}

func totalBytes(msgs []core.Message) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
	}
	return n
}

func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > 24 {
		return string(r[:24])
	}
	return s
}

func compactArgs(args map[string]any) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		if k != "intent" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		s := fmt.Sprint(args[k])
		if len(s) > 60 {
			s = s[:60] + "…"
		}
		parts = append(parts, k+"="+s)
	}
	return strings.Join(parts, " ")
}

func actionCommand(tool string, args map[string]any) string {
	if c, ok := args["command"].(string); ok {
		return c
	}
	return compactArgs(args)
}

func callHash(name string, args map[string]any, cwd string) string {
	cp := map[string]any{}
	for k, v := range args {
		if k == "intent" {
			continue
		}
		if s, ok := v.(string); ok {
			s = strings.Join(strings.Fields(s), " ")
			if k == "path" || k == "cwd" {
				if !filepath.IsAbs(s) {
					s = filepath.Join(cwd, s)
				}
			}
			cp[k] = s
		} else {
			cp[k] = v
		}
	}
	b, _ := json.Marshal(cp)
	sum := sha256.Sum256(append([]byte(name+"|"), b...))
	return fmt.Sprintf("%x", sum[:8])
}

func resultHash(res core.ToolResult) string {
	sum := sha256.Sum256([]byte(res.Summary + "\x00" + res.Data + "\x00" + res.Error))
	return fmt.Sprintf("%x", sum[:8])
}
