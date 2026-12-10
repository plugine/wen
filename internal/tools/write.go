package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wen/internal/core"
)

// writeTool creates/overwrites/appends files atomically, keeping the
// pre-change content in an audit blob for undo.
type writeTool struct{ r *Registry }

func (t *writeTool) Name() string { return "write" }

func (t *writeTool) Schema() core.FuncSchema {
	return core.FuncSchema{
		Name:        "write",
		Description: "写整个文件。create 遇已存在文件会报错（防误覆盖）；overwrite/append 自动留原文可撤销。自动创建父目录。小改动优先用 edit。",
		Parameters: objParams(map[string]any{
			"path":    strProp("文件路径"),
			"content": strProp("文件内容"),
			"mode":    enumProp("默认 create", "create", "overwrite", "append"),
		}, "path", "content"),
	}
}

func (t *writeTool) Run(ctx context.Context, args map[string]any) core.ToolResult {
	start := time.Now()
	o := t.r.o
	p := argString(args, "path")
	if p == "" {
		return stamp(start, failf("缺少 path 参数"))
	}
	content := argString(args, "content")
	mode := argString(args, "mode")
	if mode == "" {
		mode = "create"
	}
	if mode != "create" && mode != "overwrite" && mode != "append" {
		return stamp(start, failf("非法 mode %q（应为 create/overwrite/append）", mode))
	}
	abs := resolvePath(o.Cwd, p)

	st, statErr := os.Stat(abs)
	exists := statErr == nil
	if exists && st.IsDir() {
		return stamp(start, failf("%s 是目录，无法写入", abs))
	}
	if mode == "create" && exists {
		return stamp(start, failf("文件 %s 已存在：改用 mode=overwrite，或用 edit 做局部修改", abs))
	}
	if mode != "create" && !exists {
		// append/overwrite 一个不存在的文件等价于新建，宽容处理但如实标注。
		mode = "create"
	}

	// 自动创建父目录，并把新建目录记入 Change.CreatedDirs。
	dir := dirOf(abs)
	created := missingAncestors(dir)
	if len(created) > 0 {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return stamp(start, fail("创建父目录失败", err))
		}
	}

	perm := os.FileMode(0o644)
	var original []byte
	blobPath := ""
	if exists {
		perm = st.Mode().Perm() // 保留原文件权限
		var err error
		original, err = os.ReadFile(abs)
		if err != nil {
			return stamp(start, fail("读取原文件失败", err))
		}
		if mode == "overwrite" || mode == "append" {
			blobPath = t.r.blob(original, blobExt(abs))
		}
	}

	final := []byte(content)
	if mode == "append" {
		final = append(append([]byte{}, original...), content...)
	}

	if err := atomicWrite(abs, final, perm); err != nil {
		return stamp(start, fail("写入失败", err))
	}

	// 后置校验：stat 大小 + 重读内容 hash 必须一致。
	if err := verifyWritten(abs, final); err != nil {
		return stamp(start, core.ToolResult{
			OK:      false,
			Summary: "写入后校验失败",
			Error:   err.Error(),
			Meta: map[string]any{"changes": []core.Change{{
				Kind: mode, Path: abs, BlobPath: blobPath, CreatedDirs: created,
			}}},
		})
	}

	action := map[string]string{"create": "已创建", "overwrite": "已覆盖", "append": "已追加"}[mode]
	lines := strings.Count(content, "\n")
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		lines++
	}
	return stamp(start, core.ToolResult{
		OK:      true,
		Summary: fmt.Sprintf("%s %s（%d 行，%d 字节）", action, abs, lines, len(final)),
		Data:    fmt.Sprintf("%s %s，mode=%s，%d 字节", action, abs, mode, len(final)),
		Meta: map[string]any{"changes": []core.Change{{
			Kind: mode, Path: abs, BlobPath: blobPath, CreatedDirs: created,
		}}},
	})
}

func dirOf(abs string) string { return filepath.Dir(abs) }

// verifyWritten re-stats and re-reads the file, comparing size and hash.
func verifyWritten(abs string, want []byte) error {
	st, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("写入后 stat 失败: %w", err)
	}
	if st.Size() != int64(len(want)) {
		return fmt.Errorf("写入后大小不一致：期望 %d 字节，实际 %d 字节", len(want), st.Size())
	}
	got, err := os.ReadFile(abs)
	if err != nil {
		return fmt.Errorf("写入后重读失败: %w", err)
	}
	if !bytes.Equal(sha256Bytes(got), sha256Bytes(want)) {
		return fmt.Errorf("写入后内容 hash 不一致（期望 %x）", sha256Bytes(want)[:8])
	}
	return nil
}
