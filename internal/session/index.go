// Package session implements the session index and context injection
// (design 4.8)：~/.wen/index.jsonl 追加索引（flock 防并发）、尾部反向扫描、
// 分级注入文本、规则化 undo 清单、messages.json 读取。
// 依赖方向：只依赖 core 与标准库。
package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"wen/internal/core"
)

// Action 是一次工具动作的一行摘要（注入"完整动作清单"用）。
type Action struct {
	Tool    string   `json:"tool"`
	Intent  string   `json:"intent"`
	Command string   `json:"command,omitempty"` // shell 命令或关键参数摘要
	Paths   []string `json:"paths,omitempty"`
	Result  string   `json:"result"` // 一行结果摘要
	OK      bool     `json:"ok"`
}

// UndoOp 是一条规则生成的逆操作。字段语义按 Kind 区分（与 cmd/wen undo 对齐）：
//   - restore_trash：To=被删文件原绝对路径；TrashPath=回收站内具体文件的
//     绝对路径（含 basename，不是目录）；
//   - restore_blob：To=目标文件绝对路径；BlobPath=原文 blob 绝对路径；
//   - reverse_move：From=文件当前所在路径（当年移动的目标）；To=要移回的原路径；
//   - delete_created：Path=要删除的新建文件绝对路径。
type UndoOp struct {
	Kind      string `json:"kind"` // restore_trash|restore_blob|reverse_move|delete_created
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	Path      string `json:"path,omitempty"` // delete_created 用
	TrashPath string `json:"trash_path,omitempty"`
	BlobPath  string `json:"blob_path,omitempty"`
	Desc      string `json:"desc"` // 中文人类可读逆操作说明
}

// IndexEntry 是 index.jsonl 的一行：一场任务的完整索引记录。
type IndexEntry struct {
	ID         string        `json:"id"`
	TS         time.Time     `json:"ts"`
	Project    string        `json:"project"`
	Cwd        string        `json:"cwd"`
	Goal       string        `json:"goal"`
	Result     string        `json:"result"`           // 答案首行（tier2/3 与 sessions 列表用）
	Answer     string        `json:"answer,omitempty"` // 完整最终答案（≤900 字节，tier1 续接用；旧条目无此字段）
	Status     string        `json:"status"`           // success|failed|cancelled|budget|error
	Steps      int           `json:"steps"`
	Tools      int           `json:"tools"`
	Usage      core.Usage    `json:"usage"`
	Cost       float64       `json:"cost"`
	CostKnown  bool          `json:"cost_known"`
	Model      string        `json:"model"`
	DurationMS int64         `json:"duration_ms"`
	Changes    []core.Change `json:"changes,omitempty"`
	Undo       []UndoOp      `json:"undo,omitempty"`
	Actions    []Action      `json:"actions,omitempty"`
}

// AppendIndex 向 home/index.jsonl 追加一行，全程持有 home/index.lock 的
// flock 排他锁，防并发 REPL/多终端相互踩。
func AppendIndex(home string, e IndexEntry) error {
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	lf, err := os.OpenFile(filepath.Join(home, "index.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("session: flock index: %w", err)
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(home, "index.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(data, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// Recent 从 index.jsonl 尾部按块反向扫描取最近 30 行解析，然后筛选：
// 上一场（全局最新一条）无论如何排第一；其余优先同 project；
// 不足 n 条再补最近的其它项目条目。返回按时间新→旧，最多 n 条。
// 文件不存在视为空历史，返回 (nil, nil)。
func Recent(home, project string, n int) ([]IndexEntry, error) {
	if n <= 0 {
		return nil, nil
	}
	lines, err := tailLines(filepath.Join(home, "index.jsonl"), 30)
	if err != nil {
		return nil, err
	}
	var all []IndexEntry
	for _, ln := range lines {
		var e IndexEntry
		if err := json.Unmarshal([]byte(ln), &e); err != nil || e.ID == "" {
			continue // 坏行静默跳过
		}
		all = append(all, e)
	}
	if len(all) == 0 {
		return nil, nil
	}
	// 新→旧（稳定排序，时间相同保持文件先后）。
	sort.SliceStable(all, func(i, j int) bool { return all[i].TS.After(all[j].TS) })

	picked := make([]IndexEntry, 0, n)
	seen := make(map[string]bool)
	add := func(e IndexEntry) bool {
		if seen[e.ID] || len(picked) >= n {
			return false
		}
		seen[e.ID] = true
		picked = append(picked, e)
		return true
	}
	add(all[0]) // 上一场全局最新，永远第一
	for _, e := range all[1:] {
		if e.Project == project {
			add(e)
		}
	}
	for _, e := range all[1:] {
		if e.Project != project {
			add(e)
		}
	}
	return picked, nil
}

// FindEntry 扫 index.jsonl 匹配 id 前缀（≥4 字符）。
// 无匹配报"未找到"，多个不同 id 匹配报歧义错误；同一 id 重复出现取最新一条。
func FindEntry(home, idOrPrefix string) (IndexEntry, error) {
	if len(idOrPrefix) < 4 {
		return IndexEntry{}, fmt.Errorf("session: id 前缀至少 4 字符，得到 %q", idOrPrefix)
	}
	f, err := os.Open(filepath.Join(home, "index.jsonl"))
	if err != nil {
		return IndexEntry{}, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	matches := make(map[string]IndexEntry)
	for sc.Scan() {
		ln := bytes.TrimSpace(sc.Bytes())
		if len(ln) == 0 {
			continue
		}
		var e IndexEntry
		if err := json.Unmarshal(ln, &e); err != nil || e.ID == "" {
			continue
		}
		if strings.HasPrefix(e.ID, idOrPrefix) {
			matches[e.ID] = e // 同 id 取最后（最新）一条
		}
	}
	if err := sc.Err(); err != nil {
		return IndexEntry{}, err
	}
	switch len(matches) {
	case 0:
		return IndexEntry{}, fmt.Errorf("session: 未找到 id 前缀为 %q 的会话", idOrPrefix)
	case 1:
		for _, e := range matches {
			return e, nil
		}
	}
	ids := make([]string, 0, len(matches))
	for id := range matches {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return IndexEntry{}, fmt.Errorf("session: id 前缀 %q 有歧义，匹配 %d 场: %s", idOrPrefix, len(ids), strings.Join(ids, ", "))
}

// tailLines 从文件尾部按块（4KB）反向读取，返回最后 maxLines 个非空行
// （旧→新顺序），不整文件加载。文件不存在返回 (nil, nil)。
func tailLines(path string, maxLines int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	const block = 4096
	pos := st.Size()
	var acc []byte
	for pos > 0 {
		n := int64(block)
		if pos < n {
			n = pos
		}
		pos -= n
		chunk := make([]byte, n)
		if _, err := f.ReadAt(chunk, pos); err != nil && err != io.EOF {
			return nil, err
		}
		acc = append(chunk, acc...)
		// 多要一个换行，确保截断后仍有完整的 maxLines 行。
		if int64(bytes.Count(acc, []byte{'\n'})) >= int64(maxLines)+1 {
			break
		}
	}
	if pos > 0 {
		// 首行可能被块边界截断，丢弃。
		if i := bytes.IndexByte(acc, '\n'); i >= 0 {
			acc = acc[i+1:]
		} else {
			acc = nil
		}
	}
	var lines []string
	for _, ln := range strings.Split(string(acc), "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines, nil
}
