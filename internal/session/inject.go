package session

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// 分级注入的字节预算（design 4.8：≤500 tok ≈ 1500 字节；80 tok ≈ 240 字节；
// 30 tok ≈ 90 字节）。
const (
	tier1MaxBytes = 1500
	tier2MaxBytes = 240
	tier3MaxBytes = 90
)

// Injection 生成注入上下文的分级文本（design 4.8）：
//   - 第 1 场：目标原文 + 结果 + 完整动作清单 + 逆操作提示 + 距今时间（≤1500 字节）；
//   - 第 2~3 场：目标 + 结果 + 涉及路径 ≤5 个（各 ≤240 字节）；
//   - 第 4~10 场：一行 `[3h前] 目标 → 结果(成功/失败)`（各 ≤90 字节）。
//
// 超过 10 条忽略；无条目返回 ""。块之间用空行分隔。
//
// 当前 project 的判定：签名不含 project 参数，取条目中出现次数最多的
// project（Recent 优先同 project，故众数即当前项目）；平票时优先第 2 条
// 的 project（Recent 把全局最新放第 1、同 project 紧随其后），再退回第 1 条。
// 非当前 project 的条目标注 [其它项目]。
func Injection(entries []IndexEntry, now time.Time) string {
	if len(entries) == 0 {
		return ""
	}
	if len(entries) > 10 {
		entries = entries[:10]
	}
	cur := currentProject(entries)
	blocks := make([]string, 0, len(entries))
	for i, e := range entries {
		var b string
		var budget int
		switch {
		case i == 0:
			b, budget = tier1(e, now), tier1MaxBytes
		case i <= 2:
			b, budget = tier2(e, now), tier2MaxBytes
		default:
			b, budget = tier3(e, now), tier3MaxBytes
		}
		if e.Project != cur {
			b = "[其它项目] " + b
		}
		blocks = append(blocks, truncateBytes(b, budget))
	}
	return strings.Join(blocks, "\n\n")
}

func currentProject(entries []IndexEntry) string {
	count := make(map[string]int)
	for _, e := range entries {
		count[e.Project]++
	}
	best, bestN := entries[0].Project, 0
	for _, e := range entries {
		if n := count[e.Project]; n > bestN {
			best, bestN = e.Project, n
		}
	}
	// 平票：优先第 2 条的 project。
	if len(entries) > 1 && count[entries[1].Project] == bestN {
		return entries[1].Project
	}
	return best
}

// tier1 最近 1 场：完整动作清单 + 逆操作提示。
func tier1(e IndexEntry, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[上一场 · %s] 目标: %s\n", ago(e.TS, now), e.Goal)
	fmt.Fprintf(&b, "结果: %s（%s）\n", resultText(e), statusWord(e.Status))
	if len(e.Actions) > 0 {
		b.WriteString("动作清单:\n")
		for i, a := range e.Actions {
			mark := "✗"
			if a.OK {
				mark = "✓"
			}
			fmt.Fprintf(&b, "%d. [%s] %s", i+1, a.Tool, a.Intent)
			if a.Command != "" {
				b.WriteString(" | " + a.Command)
			}
			if len(a.Paths) > 0 {
				b.WriteString(" | " + strings.Join(a.Paths, ", "))
			}
			if a.Result != "" {
				b.WriteString(" → " + a.Result)
			}
			b.WriteString(" " + mark + "\n")
		}
	}
	if len(e.Undo) > 0 {
		b.WriteString("逆操作提示:\n")
		for _, u := range e.Undo {
			b.WriteString("- " + u.Desc + "\n")
		}
		fmt.Fprintf(&b, "（如需撤销: wen undo %s）", idPrefix(e.ID))
	}
	return strings.TrimRight(b.String(), "\n")
}

// tier2 第 2~3 场：目标 + 结果 + 涉及路径（最多 5 个）。
func tier2(e IndexEntry, now time.Time) string {
	s := fmt.Sprintf("[%s] 目标: %s → 结果: %s（%s）", ago(e.TS, now), e.Goal, resultText(e), statusWord(e.Status))
	if paths := involvedPaths(e, 5); len(paths) > 0 {
		s += "\n路径: " + strings.Join(paths, ", ")
	}
	return s
}

// tier3 第 4~10 场：一行 `[3h前] 目标 → 结果(成功/失败)`。
func tier3(e IndexEntry, now time.Time) string {
	return fmt.Sprintf("[%s] %s → %s(%s)", ago(e.TS, now), e.Goal, resultText(e), statusWord(e.Status))
}

// involvedPaths 汇总动作与变更涉及的路径，去重，最多 max 个。
func involvedPaths(e IndexEntry, max int) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		if p == "" || seen[p] || len(out) >= max {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, a := range e.Actions {
		for _, p := range a.Paths {
			add(p)
		}
	}
	for _, c := range e.Changes {
		add(c.Path)
	}
	return out
}

func resultText(e IndexEntry) string {
	if e.Result != "" {
		return e.Result
	}
	return statusWord(e.Status)
}

func statusWord(status string) string {
	switch status {
	case "success":
		return "成功"
	case "failed":
		return "失败"
	case "cancelled":
		return "已取消"
	case "budget":
		return "预算耗尽"
	case "error":
		return "出错"
	}
	return "未知"
}

// ago 紧凑的中文距今时间：刚刚 / 12m前 / 3h前 / 2d前。
func ago(ts, now time.Time) string {
	d := now.Sub(ts)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%dm前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh前", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd前", int(d.Hours()/24))
	}
}

func idPrefix(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// truncateBytes 按字节截断且不切断 UTF-8  rune，超长时以 "…" 结尾，
// 保证结果总字节数 ≤ max。
func truncateBytes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	limit := max - len("…")
	if limit < 0 {
		return "" // 连省略号都放不下
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "…"
}
