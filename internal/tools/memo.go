package tools

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"wen/internal/core"
)

// memoTool reads/writes wen's markdown memory files under Home/memory.
// Writing inside Home needs no approval (policy's call, not the tool's).
type memoTool struct{ r *Registry }

func (t *memoTool) Name() string { return "memo" }

func (t *memoTool) Schema() core.FuncSchema {
	return core.FuncSchema{
		Name:        "memo",
		Description: "记忆读写。search 按关键词/正则检索记忆；append 追加一条≤120字的事实/偏好/位置/坑，不记流水账。",
		Parameters: objParams(map[string]any{
			"action":  enumProp("search 或 append", "search", "append"),
			"query":   strProp("search 的关键词/正则"),
			"content": strProp("append 的内容，≤120字"),
			"scope":   enumProp("默认 project", "project", "global"),
		}, "action"),
	}
}

const memoMaxHits = 20

func (t *memoTool) Run(ctx context.Context, args map[string]any) core.ToolResult {
	start := time.Now()
	action := argString(args, "action")
	scope := argString(args, "scope")
	if scope == "" {
		scope = "project"
	}
	if scope != "project" && scope != "global" {
		return stamp(start, failf("非法 scope %q（应为 project/global）", scope))
	}
	switch action {
	case "search":
		return stamp(start, t.search(ctx, argString(args, "query"), scope))
	case "append":
		return stamp(start, t.append(argString(args, "content"), scope))
	default:
		return stamp(start, failf("非法 action %q（应为 search/append）", action))
	}
}

// memoFiles lists the files a scope touches. Project scope also reads
// global.md: global preferences apply to every project.
func (t *memoTool) memoFiles(scope string) []string {
	memDir := filepath.Join(t.r.o.Home, "memory")
	global := filepath.Join(memDir, "global.md")
	if scope == "global" {
		return []string{global}
	}
	root := t.r.o.GitRoot
	if root == "" {
		root = t.r.o.Cwd
	}
	proj := filepath.Join(memDir, core.ProjectSlug(root)+".md")
	return []string{proj, global}
}

func (t *memoTool) search(ctx context.Context, query, scope string) core.ToolResult {
	if strings.TrimSpace(query) == "" {
		return failf("search 需要 query 参数")
	}
	var files []string
	for _, f := range t.memoFiles(scope) {
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return core.ToolResult{OK: true, Summary: "记忆为空（无命中）", Data: "(记忆文件不存在)"}
	}

	hits, ok := rgSearch(ctx, query, files)
	if !ok {
		hits = builtinSearch(query, files)
	}
	truncated := len(hits) > memoMaxHits
	if truncated {
		hits = hits[:memoMaxHits]
	}
	data := strings.Join(hits, "\n")
	if len(hits) == 0 {
		data = "(无命中)"
	}
	if truncated {
		data += fmt.Sprintf("\n(命中超过 %d 行，仅显示前 %d 行，请细化 query)", memoMaxHits, memoMaxHits)
	}
	text, cut, blob := t.r.Truncate(data)
	meta := map[string]any{"hits": len(hits), "truncated": cut || truncated}
	if blob != "" {
		meta["blob"] = blob
	}
	return core.ToolResult{
		OK:      true,
		Summary: fmt.Sprintf("记忆命中 %d 条", len(hits)),
		Data:    text,
		Meta:    meta,
	}
}

// rgSearch prefers ripgrep (--line-number). ok=false means rg is absent
// or failed, and the caller should fall back to the builtin scan.
// Exit code 1 simply means "no matches".
func rgSearch(ctx context.Context, query string, files []string) (hits []string, ok bool) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		return nil, false
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	argv := append([]string{"--line-number", "--no-heading", "--with-filename", "--color=never", "--", query}, files...)
	cmd := exec.CommandContext(cctx, rg, argv...)
	out, err := cmd.Output()
	if err != nil {
		if ee, isExit := err.(*exec.ExitError); isExit && ee.ExitCode() == 1 {
			return nil, true // 无命中
		}
		return nil, false
	}
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line != "" {
			hits = append(hits, line)
		}
	}
	return hits, true
}

// builtinSearch scans line by line: regex when the query compiles,
// plain substring otherwise. Output mirrors rg: file:line:content.
func builtinSearch(query string, files []string) []string {
	re, err := regexp.Compile(query)
	match := func(s string) bool { return strings.Contains(s, query) }
	if err == nil {
		match = re.MatchString
	}
	var hits []string
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		n := 0
		for sc.Scan() {
			n++
			if match(sc.Text()) {
				hits = append(hits, fmt.Sprintf("%s:%d:%s", f, n, sc.Text()))
				if len(hits) > memoMaxHits { // 只需知道是否超限
					fh.Close()
					return hits
				}
			}
		}
		fh.Close()
	}
	return hits
}

// secretPatterns rejects credential-looking content before it ever
// reaches disk (design §4.9 敏感信息过滤).
var secretPatterns = regexp.MustCompile(
	`sk-[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{16,}|AKIA[0-9A-Z]{12,}|(?i:password\s*=)|(?i:bearer\s+\S)|PRIVATE KEY`)

func (t *memoTool) append(content, scope string) core.ToolResult {
	content = strings.TrimSpace(content)
	if content == "" {
		return failf("append 需要 content 参数")
	}
	if secretPatterns.MatchString(content) {
		return failf("内容疑似含密钥/凭据，已拒绝写入记忆")
	}
	// 单行化并按 rune 截断到 120 字。
	content = strings.Join(strings.Fields(content), " ")
	if runes := []rune(content); len(runes) > 120 {
		content = string(runes[:120])
	}

	file := t.memoFiles(scope)[0]
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return fail("创建记忆目录失败", err)
	}
	line := fmt.Sprintf("- [%s] [%s] %s\n", time.Now().Format(time.RFC3339), scope, content)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fail("打开记忆文件失败", err)
	}
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		return fail("写入记忆失败", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fail("写入记忆失败", err)
	}
	if err := f.Close(); err != nil {
		return fail("写入记忆失败", err)
	}
	return core.ToolResult{
		OK:      true,
		Summary: fmt.Sprintf("已记入 %s 记忆：%s", scope, file),
		Data:    line,
		Meta:    map[string]any{"changes": []core.Change{{Kind: "append", Path: file}}},
	}
}
