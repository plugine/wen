package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wen/internal/core"
)

// lsTool lists directories in pure Go: structured, token-cheap,
// cross-platform, read-only (never asks for approval).
type lsTool struct{ r *Registry }

func (t *lsTool) Name() string { return "ls" }

func (t *lsTool) Schema() core.FuncSchema {
	return core.FuncSchema{
		Name:        "ls",
		Description: "列目录：名称+类型(d/f/l)+大小+相对修改时间，上限300条。只读免审批，优先于 shell ls。",
		Parameters: objParams(map[string]any{
			"path":           strProp("目录，默认当前目录"),
			"depth":          intProp("递归深度，默认1上限3"),
			"glob":           strProp("可选，匹配条目名，如 *.go"),
			"include_hidden": boolProp("含隐藏条目，默认 false"),
		}),
	}
}

const lsMaxEntries = 300

func (t *lsTool) Run(ctx context.Context, args map[string]any) core.ToolResult {
	start := time.Now()
	p := argString(args, "path")
	if p == "" {
		p = "."
	}
	root := resolvePath(t.r.o.Cwd, p)
	depth := argInt(args, "depth", 1)
	if depth < 1 {
		depth = 1
	}
	if depth > 3 {
		depth = 3
	}
	pattern := argString(args, "glob")
	if pattern != "" {
		if _, err := filepath.Match(pattern, "x"); err != nil {
			return stamp(start, failf("非法 glob %q: %v", pattern, err))
		}
	}
	includeHidden := argBool(args, "include_hidden", false)

	st, err := os.Stat(root)
	if err != nil {
		return stamp(start, fail("无法列目录", err))
	}
	if !st.IsDir() {
		return stamp(start, failf("%s 不是目录（读文件请用 read）", root))
	}

	w := &lsWalker{pattern: pattern, hidden: includeHidden, max: lsMaxEntries}
	w.walk(root, "", depth)

	header := fmt.Sprintf("%s（共 %d 项）", root, w.total)
	if w.total > len(w.lines) {
		header += fmt.Sprintf("，仅显示前 %d 项，可用 glob 或更精确 path 缩小范围", len(w.lines))
	}
	body := strings.Join(w.lines, "\n")
	if w.total == 0 {
		body = "(空目录或无匹配条目)"
	}
	if len(w.errs) > 0 {
		body += "\n(跳过不可读目录: " + strings.Join(w.errs, ", ") + ")"
	}
	text, truncated, blob := t.r.Truncate(header + "\n" + body)
	meta := map[string]any{"entries": w.total, "truncated": truncated || w.total > len(w.lines)}
	if blob != "" {
		meta["blob"] = blob
	}
	return stamp(start, core.ToolResult{
		OK:      true,
		Summary: fmt.Sprintf("列出 %s：%d 项", root, w.total),
		Data:    text,
		Meta:    meta,
	})
}

type lsWalker struct {
	pattern string
	hidden  bool
	max     int
	lines   []string
	total   int
	errs    []string
}

// walk collects entries up to max lines but keeps counting the total.
// rel is the path relative to the ls root ("" at top level).
func (w *lsWalker) walk(dir, rel string, depth int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		w.errs = append(w.errs, relOrBase(rel, dir))
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !w.hidden && strings.HasPrefix(name, ".") {
			continue
		}
		childRel := name
		if rel != "" {
			childRel = rel + "/" + name
		}
		if w.pattern == "" || matchName(w.pattern, name) {
			w.total++
			if len(w.lines) < w.max {
				w.lines = append(w.lines, w.format(childRel, e))
			}
		}
		// 目录继续下钻（不跟随符号链接）；隐藏目录默认整体跳过。
		if depth > 1 && e.IsDir() && (w.hidden || !strings.HasPrefix(name, ".")) {
			w.walk(filepath.Join(dir, name), childRel, depth-1)
		}
	}
}

func matchName(pattern, name string) bool {
	ok, _ := filepath.Match(pattern, name)
	return ok
}

func (w *lsWalker) format(rel string, e os.DirEntry) string {
	typ := "f"
	var size int64
	mtime := time.Time{}
	if info, err := e.Info(); err == nil { // DirEntry.Info 不跟随符号链接
		size = info.Size()
		mtime = info.ModTime()
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			typ = "l"
		case info.IsDir():
			typ = "d"
		}
	}
	when := "未知时间"
	if !mtime.IsZero() {
		when = relTime(mtime)
	}
	return fmt.Sprintf("%s  %s  %s  %s", rel, typ, humanSize(size), when)
}

func relOrBase(rel, dir string) string {
	if rel != "" {
		return rel
	}
	return filepath.Base(dir)
}
