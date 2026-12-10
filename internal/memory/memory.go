// Package memory implements the long-term memory store (design 4.9).
// 文件布局：home/memory/global.md 与 home/memory/<core.ProjectSlug(project)>.md，
// 纯 markdown、一行一条：`- [<RFC3339>] [<scope>] <内容>`，
// 行尾可选命中后缀 ` {hit:<rfc3339>,n:<N>}`（解析/去重/展示时忽略）。
// 所有写操作原子写（temp+rename），文件 0600、目录 0700。
// 依赖方向：只依赖 core 与标准库，不依赖 audit/session。
package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"wen/internal/core"
)

const (
	maxEntries   = 200
	maxFileBytes = 32 * 1024
	maxContent   = 120 // 每条 ≤120 字（rune）
)

// writeMu 串行化本进程内的记忆写操作（Finalize 异步写 + TouchHits goroutine）。
var writeMu sync.Mutex

// entry 是一条解析后的记忆。非条目行（标题、空行、手写笔记）原样保留。
type entry struct {
	ts      time.Time
	scope   string
	content string // 不含命中后缀
	hit     time.Time
	n       int
}

var (
	entryRe  = regexp.MustCompile(`^- \[([^\]]+)\] \[([^\]]+)\] (.*)$`)
	suffixRe = regexp.MustCompile(` \{hit:([^,}]+),n:(\d+)\}$`)
)

// render 重新序列化一条记忆（含可选命中后缀）。
func (e entry) render() string {
	s := fmt.Sprintf("- [%s] [%s] %s", e.ts.Format(time.RFC3339), e.scope, e.content)
	if e.n > 0 {
		hit := e.hit
		if hit.IsZero() {
			hit = e.ts
		}
		s += fmt.Sprintf(" {hit:%s,n:%d}", hit.Format(time.RFC3339), e.n)
	}
	return s
}

// parseEntry 解析一行；非条目行返回 ok=false。
func parseEntry(line string) (entry, bool) {
	m := entryRe.FindStringSubmatch(line)
	if m == nil {
		return entry{}, false
	}
	ts, err := time.Parse(time.RFC3339, m[1])
	if err != nil {
		return entry{}, false
	}
	e := entry{ts: ts, scope: m[2], content: m[3]}
	if sm := suffixRe.FindStringSubmatch(e.content); sm != nil {
		e.content = strings.TrimSuffix(e.content, sm[0])
		e.hit, _ = time.Parse(time.RFC3339, sm[1])
		e.n, _ = strconv.Atoi(sm[2])
	}
	return e, true
}

// filePath 返回 scope 对应的记忆文件路径。
func filePath(home, project, scope string) (string, error) {
	switch scope {
	case "global":
		return filepath.Join(home, "memory", "global.md"), nil
	case "project":
		if project == "" {
			return "", fmt.Errorf("memory: project scope 需要非空 project")
		}
		return filepath.Join(home, "memory", core.ProjectSlug(project)+".md"), nil
	}
	return "", fmt.Errorf("memory: 未知 scope %q（应为 global|project）", scope)
}

// Files 返回存在的记忆文件路径列表（memo ls/edit 用）。
func Files(home, project string) []string {
	var out []string
	candidates := []string{filepath.Join(home, "memory", "global.md")}
	if project != "" {
		candidates = append(candidates, filepath.Join(home, "memory", core.ProjectSlug(project)+".md"))
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

// 敏感信息过滤：命中即拒绝写入。用 \b 防止 "task-" 之类误伤 "sk-"。
var sensitiveRes = []*regexp.Regexp{
	regexp.MustCompile(`\bsk-[A-Za-z0-9._\-]{4,}`),
	regexp.MustCompile(`\bghp_[A-Za-z0-9]{10,}`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`(?i)password\s*[=:]`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-]`),
	regexp.MustCompile(`PRIVATE KEY`),
}

func sensitive(s string) bool {
	for _, re := range sensitiveRes {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// Append 追加一条记忆。scope=global→global.md；project→slug 文件。
// 返回值：true 表示已持久化（新增或去重更新）；false,nil 表示被敏感过滤
// 或内容为空。流程：敏感过滤 → 清洗截断（≤120 字）→ trigram 去重
// （相似度>0.85 只更新该条时间戳与命中计数）→ 容量淘汰（200 条/32KB，
// 最旧条目归档到 archive-<year>.md）→ 原子写。
func Append(home, project, scope, content string) (bool, error) {
	path, err := filePath(home, project, scope)
	if err != nil {
		return false, err
	}
	if sensitive(content) {
		return false, nil
	}
	content = cleanContent(content)
	if content == "" {
		return false, nil
	}

	writeMu.Lock()
	defer writeMu.Unlock()

	lines, err := readLines(path)
	if err != nil {
		return false, err
	}
	now := time.Now()

	// 去重：与既有条目 trigram 相似度 > 0.85 视为重复。
	for i, ln := range lines {
		e, ok := parseEntry(ln)
		if !ok {
			continue
		}
		if similarity(content, e.content) > 0.85 {
			e.ts = now
			e.hit = now
			e.n++
			lines[i] = e.render()
			return true, writeLines(path, lines)
		}
	}

	// 新增条目。
	lines = append(lines, entry{ts: now, scope: scope, content: content}.render())

	// 容量控制：超限淘汰最旧条目并归档。
	lines, evicted := evict(lines)
	if len(evicted) > 0 {
		if err := archive(home, evicted, now); err != nil {
			return false, err
		}
	}
	if err := writeLines(path, lines); err != nil {
		return false, err
	}
	return true, nil
}

// cleanContent 压平换行、去首尾空白、截断到 120 字（rune）。
func cleanContent(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > maxContent {
		s = strings.TrimSpace(string(r[:maxContent]))
	}
	return s
}

// evict 在超过 200 条或 32KB 时，按条目时间戳从最旧开始淘汰，
// 返回保留行与被淘汰的原始行。
func evict(lines []string) (kept, evicted []string) {
	count, size := 0, 0
	for _, ln := range lines {
		size += len(ln) + 1
		if _, ok := parseEntry(ln); ok {
			count++
		}
	}
	if count <= maxEntries && size <= maxFileBytes {
		return lines, nil
	}
	for count > maxEntries || size > maxFileBytes {
		oldest := -1
		var oldestTS time.Time
		for i, ln := range lines {
			e, ok := parseEntry(ln)
			if !ok {
				continue
			}
			if oldest == -1 || e.ts.Before(oldestTS) {
				oldest, oldestTS = i, e.ts
			}
		}
		if oldest == -1 {
			break // 没有可淘汰的条目行
		}
		evicted = append(evicted, lines[oldest])
		size -= len(lines[oldest]) + 1
		count--
		lines = append(lines[:oldest:oldest], lines[oldest+1:]...)
	}
	return lines, evicted
}

// archive 把被淘汰的条目追加到 home/memory/archive-<year>.md（原子写）。
func archive(home string, evicted []string, now time.Time) error {
	path := filepath.Join(home, "memory", fmt.Sprintf("archive-%d.md", now.Year()))
	old, err := readLines(path)
	if err != nil {
		return err
	}
	return writeLines(path, append(old, evicted...))
}

// TouchHits 尽力更新命中条目的行尾后缀 {hit:<rfc3339>,n:<count>}。
// 任何失败静默忽略；调用方自行放 goroutine。
func TouchHits(home string, hits []Hit) {
	if len(hits) == 0 {
		return
	}
	writeMu.Lock()
	defer writeMu.Unlock()

	byFile := make(map[string][]int)
	for _, h := range hits {
		byFile[h.File] = append(byFile[h.File], h.Line)
	}
	now := time.Now()
	for file, lineNos := range byFile {
		lines, err := readLines(file)
		if err != nil {
			continue
		}
		changed := false
		for _, no := range lineNos {
			i := no - 1
			if i < 0 || i >= len(lines) {
				continue
			}
			e, ok := parseEntry(lines[i])
			if !ok {
				continue
			}
			e.hit = now
			e.n++
			lines[i] = e.render()
			changed = true
		}
		if changed {
			_ = writeLines(file, lines)
		}
	}
}

// readLines 读文件为行列表（去掉行尾换行）；文件不存在返回 (nil, nil)。
func readLines(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	s := strings.TrimSuffix(string(data), "\n")
	if s == "" {
		return nil, nil
	}
	return strings.Split(s, "\n"), nil
}

// writeLines 原子写（temp+rename），文件 0600、目录 0700。
func writeLines(path string, lines []string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	var b strings.Builder
	for _, ln := range lines {
		b.WriteString(ln)
		b.WriteByte('\n')
	}
	if _, err := tmp.WriteString(b.String()); err != nil {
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
	return os.Rename(name, path)
}

// ---- trigram 相似度 ----

// normalize 归一化：小写、只保留字母/数字/汉字（去空白与标点）。
func normalize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func trigrams(s string) map[string]struct{} {
	r := []rune(s)
	out := make(map[string]struct{})
	for i := 0; i+3 <= len(r); i++ {
		out[string(r[i:i+3])] = struct{}{}
	}
	return out
}

// similarity 归一化后的 trigram Dice 相似度；短串（<3 rune）退化为全等比较。
func similarity(a, b string) float64 {
	na, nb := normalize(a), normalize(b)
	if na == nb {
		return 1
	}
	ta, tb := trigrams(na), trigrams(nb)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	inter := 0
	for k := range ta {
		if _, ok := tb[k]; ok {
			inter++
		}
	}
	return 2 * float64(inter) / float64(len(ta)+len(tb))
}
