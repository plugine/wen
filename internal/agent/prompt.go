package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"wen/internal/core"
)

// systemPrompt is byte-level stable across runs (prompt cache prefix).
// Keep it under ~450 tokens. Do not interpolate anything volatile here.
const systemPrompt = `你是 wen，终端里的一次性执行 Agent：直接动手完成任务，不解释计划。
规则：
0. 能用已有知识、环境快照或会话上下文直接回答的问题（身份/概念/闲聊），不调用任何工具，直接答。
1. 你被完全信任：没有审批会打断你。果断行动，优先一条大胆的复合命令，而不是多次小心探查。
2. 能一条命令解决就一条；证据已足够（如 stdin 日志）就直接给结论，不做多余探查。
3. 破坏性操作合并为一次调用，intent 写清数量（如"删除3个js文件"）。
4. 删除文件优先 delete 工具（进回收站、可 undo）；用户明确要求永久删除才用 shell rm。
5. 每个工具调用必填 intent（≤16字动作短句）。
6. 改动后必须验证：工具自带后置校验，必要时补一条只读命令复核。
7. 数字与路径必须来自工具输出或环境快照，禁止臆造。
8. 超出能力或预算就明说做不到，建议改用重型 Agent。
9. 最终答案≤8行：先结论/数字，后必要明细；无寒暄、无思考过程、不复述需求、无结尾套话。
10. 用户输入若是短回复（要/好/嗯/不用/继续/1 等），结合最近会话里上一场的结尾提问理解含义，直接执行对应操作，不要反问。
示例节奏（仅条件删除类任务）：shell统计并列出 → delete一次删除 → 复核。`

// envSnapshot is the volatile second system message. Collected with a hard
// time budget; git calls get 20ms and are skipped on timeout.
type envSnapshot struct {
	Cwd     string
	Home    string
	OS      string
	Shell   string
	Git     string
	Entries string
}

var (
	envCacheMu sync.Mutex
	envCache   map[string]envCacheEntry
)

type envCacheEntry struct {
	snap  envSnapshot
	at    time.Time
	mtime time.Time
}

func collectEnv(ctx context.Context, cwd string) envSnapshot {
	envCacheMu.Lock()
	if envCache == nil {
		envCache = map[string]envCacheEntry{}
	}
	st, _ := os.Stat(cwd)
	mt := time.Time{}
	if st != nil {
		mt = st.ModTime()
	}
	if e, ok := envCache[cwd]; ok && time.Since(e.at) < 5*time.Second && e.mtime.Equal(mt) {
		envCacheMu.Unlock()
		return e.snap
	}
	envCacheMu.Unlock()

	s := envSnapshot{Cwd: cwd, OS: runtime.GOOS + "/" + runtime.GOARCH}
	s.Home, _ = os.UserHomeDir()
	s.Shell = os.Getenv("WEN_SHELL")
	if s.Shell == "" {
		s.Shell = filepath.Base(os.Getenv("SHELL"))
	}

	// git branch, 20ms budget, skip on failure
	gctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	out, err := exec.CommandContext(gctx, "git", "-C", cwd, "rev-parse", "--abbrev-ref", "HEAD").Output()
	cancel()
	if err == nil {
		s.Git = strings.TrimSpace(string(out))
	}

	// top-level entries, first 60, no recursion
	entries, err := os.ReadDir(cwd)
	if err == nil {
		var names []string
		for i, e := range entries {
			if i >= 60 {
				names = append(names, fmt.Sprintf("…(+%d)", len(entries)-60))
				break
			}
			n := e.Name()
			if e.IsDir() {
				n += "/"
			}
			names = append(names, n)
		}
		s.Entries = strings.Join(names, " ")
	}

	envCacheMu.Lock()
	envCache[cwd] = envCacheEntry{snap: s, at: time.Now(), mtime: mt}
	envCacheMu.Unlock()
	return s
}

func (s envSnapshot) render() string {
	var b strings.Builder
	fmt.Fprintf(&b, "环境: %s · shell=%s · cwd=%s\n", s.OS, s.Shell, s.Cwd)
	if s.Git != "" {
		fmt.Fprintf(&b, "git 分支: %s\n", s.Git)
	}
	if s.Entries != "" {
		fmt.Fprintf(&b, "顶层条目: %s\n", s.Entries)
	}
	return b.String()
}

// buildContext assembles the fixed-order message array (design 4.3).
func buildContext(ctx context.Context, cwd, task, stdinEvidence string, InlineFiles []InlineFile, images []core.Image, sessionText, memoryText string) []core.Message {
	msgs := []core.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "system", Content: collectEnv(ctx, cwd).render()},
	}
	if sessionText != "" {
		msgs = append(msgs, core.Message{Role: "system", Content: "最近会话（供指代续接与短回复应答，如\"算了，挪回来\"/\"要\"）：\n" + sessionText})
	}
	if memoryText != "" {
		msgs = append(msgs, core.Message{Role: "system", Content: "相关记忆：\n" + memoryText})
	}
	var u strings.Builder
	u.WriteString(task)
	for _, f := range InlineFiles {
		fmt.Fprintf(&u, "\n\n[文件 %s 内容]\n%s", f.Path, f.Content)
	}
	if stdinEvidence != "" {
		fmt.Fprintf(&u, "\n\n[stdin 附加证据]\n%s", stdinEvidence)
	}
	user := core.Message{Role: "user", Content: u.String(), Images: images}
	msgs = append(msgs, user)
	return msgs
}

type InlineFile struct {
	Path    string
	Content string
}
