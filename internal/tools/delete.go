package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"wen/internal/core"
)

// deleteTool moves paths into the session trash (~/.wen/trash/…) so
// `wen undo` can restore them. Hard red lines are refused outright.
type deleteTool struct{ r *Registry }

func (t *deleteTool) Name() string { return "delete" }

func (t *deleteTool) Schema() core.FuncSchema {
	return core.FuncSchema{
		Name:        "delete",
		Description: "删除文件/目录，默认移入回收站可恢复。目录需 recursive=true；符号链接只删链接。批量合并为一次调用，intent 写清数量。",
		Parameters: objParams(map[string]any{
			"paths": map[string]any{
				"type": "array", "items": map[string]any{"type": "string"},
				"description": "待删路径列表",
			},
			"recursive": boolProp("删目录时须 true，默认 false"),
		}, "paths"),
	}
}

func (t *deleteTool) Run(ctx context.Context, args map[string]any) core.ToolResult {
	start := time.Now()
	o := t.r.o
	raw := argStrings(args, "paths")
	if len(raw) == 0 {
		return stamp(start, failf("缺少 paths 参数"))
	}
	recursive := argBool(args, "recursive", false)

	// 先整体做硬红线检查：任何一条命中即整批拒绝（不是审批，是拒绝）。
	absPaths := make([]string, len(raw))
	for i, p := range raw {
		abs := resolvePath(o.Cwd, p)
		if reason, blocked := deleteRedLine(abs, o); blocked {
			return stamp(start, failf("拒绝删除 %s：%s", abs, reason))
		}
		absPaths[i] = abs
	}

	session := o.SessionID
	if session == "" {
		session = "default"
	}
	var changes []core.Change
	var errs []string
	for _, abs := range absPaths {
		ch, err := t.deleteOne(abs, session, recursive)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", abs, err))
			continue
		}
		changes = append(changes, ch)
	}

	meta := map[string]any{}
	if len(changes) > 0 {
		meta["changes"] = changes
	}
	if len(errs) > 0 {
		return stamp(start, core.ToolResult{
			OK:      false,
			Summary: fmt.Sprintf("删除部分失败：成功 %d 项，失败 %d 项", len(changes), len(errs)),
			Data:    strings.Join(errs, "\n"),
			Error:   strings.Join(errs, "; "),
			Meta:    meta,
		})
	}
	return stamp(start, core.ToolResult{
		OK:      true,
		Summary: fmt.Sprintf("已删除 %d 项（移入回收站，可恢复）", len(changes)),
		Data:    trashListing(changes),
		Meta:    meta,
	})
}

// deleteRedLine: outside cwd/git root, /, $HOME itself, any .git dir.
func deleteRedLine(abs string, o Options) (reason string, blocked bool) {
	if abs == string(filepath.Separator) {
		return "根目录 / 是硬红线", true
	}
	if h, err := os.UserHomeDir(); err == nil && abs == filepath.Clean(h) {
		return "$HOME 本身是硬红线", true
	}
	for _, seg := range strings.Split(abs, string(filepath.Separator)) {
		if seg == ".git" {
			return ".git 目录是硬红线", true
		}
	}
	if !withinRoot(abs, o.Cwd) && !withinRoot(abs, o.GitRoot) {
		return "路径在 cwd 与 git root 之外，禁止删除", true
	}
	return "", false
}

// deleteOne moves one path into the trash and verifies both ends.
func (t *deleteTool) deleteOne(abs, session string, recursive bool) (core.Change, error) {
	st, err := os.Lstat(abs) // 不跟随符号链接
	if err != nil {
		if os.IsNotExist(err) {
			return core.Change{}, fmt.Errorf("路径不存在")
		}
		return core.Change{}, err
	}
	mode := "file"
	switch {
	case st.Mode()&os.ModeSymlink != 0:
		mode = "symlink" // 只删链接不动目标
	case st.IsDir():
		mode = "dir"
		if !recursive {
			return core.Change{}, fmt.Errorf("是目录，需 recursive=true")
		}
	}

	// 回收站：Home/trash/<SessionID>/<sha256(原绝对路径) 前 16 hex>/<原文件名>
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(abs)))[:16]
	trashDir := filepath.Join(t.r.o.Home, "trash", session, hash)
	if err := os.MkdirAll(trashDir, 0o700); err != nil {
		return core.Change{}, fmt.Errorf("创建回收站目录失败: %w", err)
	}
	entry := filepath.Join(trashDir, filepath.Base(abs))
	// 同一路径重复删除时避免覆盖旧回收条目。
	for i := 1; ; i++ {
		if _, err := os.Lstat(entry); os.IsNotExist(err) {
			break
		}
		entry = filepath.Join(trashDir, fmt.Sprintf("%s.%d", filepath.Base(abs), i))
	}

	if err := movePath(abs, entry, st); err != nil {
		return core.Change{}, fmt.Errorf("移入回收站失败: %w", err)
	}

	// meta.json：原路径 / 时间 / 类型 / 大小
	metaJSON, _ := json.MarshalIndent(map[string]any{
		"original_path": abs,
		"deleted_at":    time.Now().Format(time.RFC3339),
		"mode":          mode,
		"size":          st.Size(),
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(trashDir, "meta.json"), metaJSON, 0o600); err != nil {
		return core.Change{}, fmt.Errorf("写回收站 meta.json 失败: %w", err)
	}

	// 后置校验：原路径必须不存在，回收站条目必须存在。
	if _, err := os.Lstat(abs); !os.IsNotExist(err) {
		return core.Change{}, fmt.Errorf("后置校验失败：原路径仍存在（或无法确认消失: %v）", err)
	}
	if _, err := os.Lstat(entry); err != nil {
		return core.Change{}, fmt.Errorf("后置校验失败：回收站条目缺失: %w", err)
	}
	return core.Change{Kind: "delete", Path: abs, TrashPath: entry}, nil
}

// movePath renames, falling back to copy+remove across devices (EXDEV).
// Symlinks are recreated as links, never followed.
func movePath(src, dst string, st os.FileInfo) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	var linkErr *os.LinkError
	if !errors.As(err, &linkErr) || !errors.Is(linkErr.Err, syscall.EXDEV) {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.Symlink(target, dst); err != nil {
			return err
		}
		return os.Remove(src)
	}
	if err := copyTree(src, dst, st); err != nil {
		os.RemoveAll(dst) // 失败清理半成品
		return err
	}
	return os.RemoveAll(src)
}

// copyTree copies a file or directory tree preserving modes (best effort).
func copyTree(src, dst string, st os.FileInfo) error {
	if st.IsDir() {
		if err := os.MkdirAll(dst, st.Mode().Perm()); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				return err
			}
			if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), info); err != nil {
				return err
			}
		}
		return nil
	}
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, st.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func trashListing(changes []core.Change) string {
	var sb strings.Builder
	for _, c := range changes {
		fmt.Fprintf(&sb, "%s → 回收站 %s\n", c.Path, c.TrashPath)
	}
	return strings.TrimRight(sb.String(), "\n")
}
