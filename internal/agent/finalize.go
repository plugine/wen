package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wen/internal/audit"
	"wen/internal/core"
	"wen/internal/memory"
	"wen/internal/session"
)

// finalize persists meta/messages/index/memory asynchronously (bounded flush)
// and returns the outcome unchanged except for MemoryAdded.
func finalize(ctx context.Context, d Deps, t Task, out Outcome, msgs []core.Message, start time.Time, memHits []memory.Hit) Outcome {
	cfg := d.Cfg
	undo := session.BuildUndo(out.Changes)

	d.Rec.Event("final", map[string]any{
		"status": out.Status, "answer": out.Answer, "usage": out.Usage,
		"cost": out.Cost, "cost_known": out.CostKnown, "duration_ms": out.DurationMS,
		"changes": out.Changes, "undo": undo,
	})

	entry := session.IndexEntry{
		ID: out.SessionID, TS: time.Now(), Project: cfg.Project(), Cwd: cfg.Cwd,
		Goal: t.Text, Result: firstLine(out.Answer),
		Answer: session.TruncateBytes(out.Answer, session.AnswerStoreBytes), Status: out.Status,
		Steps: out.Steps, Tools: out.ToolCount, Usage: out.Usage,
		Cost: out.Cost, CostKnown: out.CostKnown, Model: out.Model,
		DurationMS: out.DurationMS, Changes: out.Changes, Undo: undo, Actions: out.Actions,
	}

	var wg sync.WaitGroup
	var memAdded int32
	wg.Add(1)
	go func() {
		defer wg.Done()
		if ar, ok := d.Rec.(interface {
			WriteMeta(map[string]any) error
			WriteMessages([]core.Message) error
		}); ok {
			_ = ar.WriteMeta(map[string]any{
				"id": out.SessionID, "goal": t.Text, "result": out.Answer, "status": out.Status,
				"usage": out.Usage, "cost": out.Cost, "cost_known": out.CostKnown,
				"duration_ms": out.DurationMS, "model": out.Model, "cwd": cfg.Cwd,
				"changes": out.Changes, "undo": undo,
			})
			_ = ar.WriteMessages(msgs)
		}
		_ = session.AppendIndex(cfg.Home, entry)
	}()

	// memory auto-write (design-fast.md M7): rules only, three trigger
	// classes — explicit preference phrases / file changes / environment
	// facts. No LLM extraction: it wrote noise for trivial Q&A sessions
	// ("你是谁") which then biased later tasks into extra probing.
	if out.Status == "success" {
		if entries := memoryRules(t.Text, out, cfg.Project()); len(entries) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for _, e := range entries {
					if ok, _ := memory.Append(cfg.Home, cfg.Project(), e.scope, e.content); ok {
						atomic.AddInt32(&memAdded, 1)
						d.Rec.Event("memory_write", map[string]any{"scope": e.scope, "content": e.content})
					}
				}
			}()
		}
	}

	// GC is best-effort and intentionally not awaited: it must not add
	// latency to the exit path. (It still runs in the background.)
	go audit.GC(cfg.Home, cfg.Audit.RetainDays, cfg.Audit.MaxSessions, cfg.Audit.MaxMB, cfg.Audit.TrashDays)

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(150 * time.Millisecond):
	}
	out.MemoryAdded = int(atomic.LoadInt32(&memAdded))
	d.Rec.Flush(50 * time.Millisecond)
	d.Rec.Event("task_end", map[string]any{"status": out.Status, "exit_code": out.ExitCode})
	return out
}

type memEntry struct{ scope, content string }

func memoryRules(task string, out Outcome, project string) []memEntry {
	var entries []memEntry
	// explicit preference phrases
	for _, kw := range []string{"记住", "以后", "都这样"} {
		if strings.Contains(task, kw) {
			s := task
			if len([]rune(s)) > 120 {
				s = string([]rune(s)[:120])
			}
			entries = append(entries, memEntry{"global", "用户偏好: " + s})
			break
		}
	}
	// file changes fact
	if len(out.Changes) > 0 {
		kinds := map[string]int{}
		var paths []string
		for _, c := range out.Changes {
			kinds[c.Kind]++
			if len(paths) < 3 {
				paths = append(paths, filepath.Base(c.Path))
			}
		}
		var parts []string
		for k, n := range kinds {
			parts = append(parts, fmt.Sprintf("%s×%d", k, n))
		}
		entries = append(entries, memEntry{"project", fmt.Sprintf("在 %s 变更: %s (%s)", filepath.Base(project), strings.Join(parts, " "), strings.Join(paths, ", "))})
	}
	// reusable environment fact in answer
	if strings.Contains(out.Answer, "本项目") || strings.Contains(out.Answer, "该项目") {
		s := firstLine(out.Answer)
		if len([]rune(s)) > 120 {
			s = string([]rune(s)[:120])
		}
		entries = append(entries, memEntry{"project", s})
	}
	return entries
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
