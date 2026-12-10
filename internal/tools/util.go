package tools

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"wen/internal/core"
)

// ---- tolerant argument parsing (JSON numbers arrive as float64) ----

func argString(args map[string]any, key string) string {
	if s, ok := args[key].(string); ok {
		return s
	}
	return ""
}

func argInt(args map[string]any, key string, def int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

func argBool(args map[string]any, key string, def bool) bool {
	switch v := args[key].(type) {
	case bool:
		return v
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return b
		}
	}
	return def
}

// argStrings accepts []string, []any (decoded JSON) or a single string.
func argStrings(args map[string]any, key string) []string {
	switch v := args[key].(type) {
	case []string:
		return v
	case string:
		if v != "" {
			return []string{v}
		}
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// ---- paths ----

// resolvePath makes p absolute against cwd, expanding a leading ~.
// It never chroots: out-of-scope access is the policy layer's business.
func resolvePath(cwd, p string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(cwd, p))
}

// withinRoot reports whether abs equals root or lives under it.
func withinRoot(abs, root string) bool {
	if root == "" {
		return false
	}
	return abs == root || strings.HasPrefix(abs, root+string(filepath.Separator))
}

// ---- results ----

// fail builds a uniform error result.
func fail(summary string, err error) core.ToolResult {
	return core.ToolResult{OK: false, Summary: summary, Error: err.Error()}
}

// failf is fail with a formatted message.
func failf(format string, a ...any) core.ToolResult {
	msg := fmt.Sprintf(format, a...)
	return core.ToolResult{OK: false, Summary: msg, Error: msg}
}

// stamp records duration_ms on every result, success or failure.
func stamp(start time.Time, res core.ToolResult) core.ToolResult {
	if res.Meta == nil {
		res.Meta = map[string]any{}
	}
	res.Meta["duration_ms"] = time.Since(start).Milliseconds()
	return res
}

// ---- atomic file writing (shared by write / edit) ----

// atomicWrite writes data via same-dir temp file + fsync + rename,
// applying perm (the original file's mode for overwrites).
func atomicWrite(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".wen-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once rename succeeded
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// missingAncestors lists the not-yet-existing directories that MkdirAll
// would create for dir, outermost first (for Change.CreatedDirs).
func missingAncestors(dir string) []string {
	var missing []string
	for d := dir; d != "" && d != string(filepath.Separator); d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil {
			break
		}
		missing = append(missing, d)
	}
	// reverse to outermost-first
	for i, j := 0, len(missing)-1; i < j; i, j = i+1, j-1 {
		missing[i], missing[j] = missing[j], missing[i]
	}
	return missing
}

func sha256Bytes(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

// blobExt picks an audit blob extension from a file path.
func blobExt(path string) string {
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	if ext == "" || len(ext) > 8 {
		return "txt"
	}
	return ext
}

// ---- formatting ----

// humanSize renders a byte count compactly (ls / image info).
func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fK", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

// relTime renders a modification time as 刚刚 / N分钟前 / N小时前 / N天前.
func relTime(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d小时前", int(d.Hours()))
	default:
		return fmt.Sprintf("%d天前", int(d.Hours()/24))
	}
}
