package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"wen/internal/core"
)

// editTool replaces an exact, unique fragment in place — the key
// token-saving tool. Non-unique matches return candidate line numbers.
type editTool struct{ r *Registry }

func (t *editTool) Name() string { return "edit" }

func (t *editTool) Schema() core.FuncSchema {
	return core.FuncSchema{
		Name:        "edit",
		Description: "精确替换文件片段，省 token 首选。old 须唯一匹配，否则返回候选行号供补充上下文；replace_all 替换全部。",
		Parameters: objParams(map[string]any{
			"path":        strProp("文件路径"),
			"old":         strProp("原文片段，须精确且唯一"),
			"new":         strProp("替换为"),
			"replace_all": boolProp("默认 false"),
		}, "path", "old", "new"),
	}
}

func (t *editTool) Run(ctx context.Context, args map[string]any) core.ToolResult {
	start := time.Now()
	p := argString(args, "path")
	if p == "" {
		return stamp(start, failf("缺少 path 参数"))
	}
	oldStr := argString(args, "old")
	newStr := argString(args, "new")
	if oldStr == "" {
		return stamp(start, failf("old 不能为空"))
	}
	replaceAll := argBool(args, "replace_all", false)
	abs := resolvePath(t.r.o.Cwd, p)

	orig, err := os.ReadFile(abs)
	if err != nil {
		return stamp(start, fail("读取文件失败", err))
	}
	if bytes.IndexByte(orig, 0) >= 0 {
		return stamp(start, failf("%s 疑似二进制文件，拒绝编辑", abs))
	}
	content := string(orig)
	hits := strings.Count(content, oldStr)
	if hits == 0 {
		return stamp(start, failf("old 在 %s 中无匹配：请核对空白/缩进后重试", abs))
	}
	if hits > 1 && !replaceAll {
		lines := candidateLines(content, oldStr)
		return stamp(start, core.ToolResult{
			OK:      false,
			Summary: fmt.Sprintf("old 匹配 %d 处（须唯一），请补充上下文或 replace_all=true", hits),
			Error:   fmt.Sprintf("old 非唯一匹配（%d 处）", hits),
			Data:    fmt.Sprintf("候选行号: %s\n请在 old 中加入相邻行使其唯一，或设 replace_all=true。", joinInts(lines)),
			Meta:    map[string]any{"matches": hits, "candidate_lines": lines},
		})
	}

	n := 1
	if replaceAll {
		n = -1
	}
	updated := strings.Replace(content, oldStr, newStr, n)
	blobPath := t.r.blob(orig, blobExt(abs))
	perm := os.FileMode(0o644)
	if st, err := os.Stat(abs); err == nil {
		perm = st.Mode().Perm()
	}
	if err := atomicWrite(abs, []byte(updated), perm); err != nil {
		return stamp(start, fail("写入失败", err))
	}

	// 后置校验：重读确认内容 hash 与剩余命中数符合预期。
	got, err := os.ReadFile(abs)
	if err != nil {
		return stamp(start, fail("编辑后重读失败", err))
	}
	wantRemaining := strings.Count(updated, oldStr)
	gotRemaining := strings.Count(string(got), oldStr)
	if !bytes.Equal(sha256Bytes(got), sha256Bytes([]byte(updated))) || gotRemaining != wantRemaining {
		return stamp(start, core.ToolResult{
			OK:      false,
			Summary: "编辑后校验失败",
			Error:   fmt.Sprintf("编辑后校验不一致：剩余命中 %d（期望 %d），内容 hash 相符=%v", gotRemaining, wantRemaining, bytes.Equal(got, []byte(updated))),
			Meta:    map[string]any{"changes": []core.Change{{Kind: "edit", Path: abs, BlobPath: blobPath}}},
		})
	}

	return stamp(start, core.ToolResult{
		OK:      true,
		Summary: fmt.Sprintf("已替换 %d 处：%s", hits, abs),
		Data:    fmt.Sprintf("edit %s：命中并替换 %d 处，原文已存审计 blob", abs, hits),
		Meta: map[string]any{
			"replacements": hits,
			"changes":      []core.Change{{Kind: "edit", Path: abs, BlobPath: blobPath}},
		},
	})
}

// candidateLines lists 1-based line numbers of each occurrence (max 20).
func candidateLines(content, old string) []int {
	var lines []int
	base := 0
	for i := 0; i < 20; i++ {
		idx := strings.Index(content[base:], old)
		if idx < 0 {
			break
		}
		abs := base + idx
		lines = append(lines, strings.Count(content[:abs], "\n")+1)
		base = abs + len(old)
		if base >= len(content) {
			break
		}
	}
	return lines
}

func joinInts(xs []int) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = fmt.Sprintf("%d", x)
	}
	return strings.Join(parts, ", ")
}
