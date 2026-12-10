package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"wen/internal/config"
	"wen/internal/core"
	"wen/internal/input"
	"wen/internal/llm"
	"wen/internal/memory"
	"wen/internal/session"
)

func loadCfg(cwd string) config.Config {
	cfg, err := config.Load(cwd)
	if err != nil {
		fmt.Fprintln(os.Stderr, "配置错误:", err)
	}
	return cfg
}

func relTime(ts time.Time) string {
	d := time.Since(ts)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%dm前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh前", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd前", int(d.Hours()/24))
	}
}

// ---------------- init ----------------

const wrapperMarker = "# >>> wen shell wrapper >>>"

const zshWrapper = wrapperMarker + `
wen() { WEN_SHELL=zsh command wen "$@"; }
# alias 在解析期展开，noglob 作用于整行，才能真正阻止调用处的 glob 展开
alias wen='noglob wen'
# <<< wen shell wrapper <<<
`

const bashWrapper = wrapperMarker + `
wen() {
  local __wen_g=0
  case $- in *f*) __wen_g=1;; *) set -f;; esac
  WEN_SHELL=bash command wen "$@"
  local __wen_rc=$?
  [ "$__wen_g" = 0 ] && set +f
  return $__wen_rc
}
# <<< wen shell wrapper <<<
`

func cmdInit(cwd string, flags input.Flags) int {
	cfg := loadCfg(cwd)
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "无法创建", cfg.Home, err)
		return 1
	}

	// credentials
	if cfg.APIKey == "" {
		key := keyFromProjectEnv(cwd)
		if key == "" && term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Print("API key（输入不回显）: ")
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Println()
			if err == nil {
				key = strings.TrimSpace(string(b))
			}
		}
		if key == "" {
			fmt.Fprintln(os.Stderr, "未提供 API key。设置 WEN_API_KEY 后重试，或把 key 写入项目 .env（WEN_API_KEY/MASS_KEY）。")
			return 5
		}
		if err := config.SaveCredential(cfg.Home, key); err != nil {
			fmt.Fprintln(os.Stderr, "写入凭据失败:", err)
			return 1
		}
		cfg.APIKey = key
		fmt.Println("✓ 凭据已写入", filepath.Join(cfg.Home, "credentials"), "(0600)")
	} else {
		fmt.Println("✓ 凭据已存在（WEN_API_KEY 或 ~/.wen/credentials）")
	}

	// config
	cfgPath := filepath.Join(cfg.Home, "config.toml")
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		if err := config.SaveUser(cfg); err != nil {
			fmt.Fprintln(os.Stderr, "写入配置失败:", err)
			return 1
		}
		fmt.Println("✓ 默认配置已写入", cfgPath)
	} else {
		fmt.Println("✓ 配置已存在:", cfgPath)
	}

	// shell wrappers
	home, _ := os.UserHomeDir()
	shell := os.Getenv("SHELL")
	installed := []string{}
	zshrc := filepath.Join(home, ".zshrc")
	if _, err := os.Stat(zshrc); err == nil || strings.HasSuffix(shell, "zsh") {
		if appendWrapper(zshrc, zshWrapper) {
			installed = append(installed, zshrc)
		}
	}
	bashrc := filepath.Join(home, ".bashrc")
	if _, err := os.Stat(bashrc); err == nil || strings.HasSuffix(shell, "bash") {
		if appendWrapper(bashrc, bashWrapper) {
			installed = append(installed, bashrc)
		}
	}
	for _, f := range installed {
		fmt.Println("✓ shell 包装已追加:", f)
	}
	if len(installed) == 0 {
		fmt.Println("· shell 包装已存在或无 rc 文件可写")
	}
	fmt.Println("完成。重开终端或 source rc 文件后生效。bash 用户建议 set +H 关闭历史展开。")
	return 0
}

func keyFromProjectEnv(cwd string) string {
	data, err := os.ReadFile(filepath.Join(cwd, ".env"))
	if err != nil {
		return ""
	}
	vals := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if i := strings.Index(line, "="); i > 0 {
			k := strings.TrimSpace(line[:i])
			v := strings.Trim(strings.TrimSpace(line[i+1:]), `"'`)
			vals[k] = v
		}
	}
	for _, k := range []string{"WEN_API_KEY", "MASS_KEY", "OPENAI_API_KEY", "DASHSCOPE_API_KEY"} {
		if vals[k] != "" {
			return vals[k]
		}
	}
	return ""
}

func appendWrapper(path, wrapper string) bool {
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), wrapperMarker) {
		return false
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.WriteString("\n" + wrapper)
	return err == nil
}

// ---------------- doctor ----------------

func cmdDoctor(cwd string) int {
	cfg := loadCfg(cwd)
	fmt.Println(version)
	fmt.Println("配置:", filepath.Join(cfg.Home, "config.toml"))
	fmt.Println("base_url:", cfg.Model.BaseURL)
	fmt.Println("model:", cfg.Model.Name, "· vision:", cfg.Model.VisionName)
	ok := true
	if cfg.APIKey == "" {
		fmt.Println("✗ 缺少 API key（WEN_API_KEY 或 ~/.wen/credentials，运行 wen init）")
		ok = false
	} else {
		masked := cfg.APIKey
		if len(masked) > 8 {
			masked = masked[:6] + "***"
		}
		fmt.Println("✓ API key:", masked)
		cl := llm.New(llm.Config{BaseURL: cfg.Model.BaseURL, APIKey: cfg.APIKey, Model: cfg.Model.Name})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models, err := cl.Models(ctx)
		if err != nil {
			fmt.Println("✗ /models 请求失败:", err)
			return 5
		}
		fmt.Printf("✓ 服务端可达，%d 个模型\n", len(models))
		has := func(name string) bool {
			for _, m := range models {
				if m == name {
					return true
				}
			}
			return false
		}
		if has(cfg.Model.Name) {
			fmt.Println("✓ 模型存在:", cfg.Model.Name)
		} else {
			fmt.Println("✗ 模型不存在:", cfg.Model.Name)
			ok = false
			var sug []string
			for _, m := range models {
				if strings.Contains(m, "flash") && !strings.Contains(m, "realtime") && len(sug) < 8 {
					sug = append(sug, m)
				}
			}
			fmt.Println("  可用 flash 模型:", strings.Join(sug, ", "))
		}
		if cfg.Model.VisionName != "" {
			if has(cfg.Model.VisionName) {
				fmt.Println("✓ vision 模型存在:", cfg.Model.VisionName)
			} else {
				fmt.Println("✗ vision 模型不存在:", cfg.Model.VisionName, "（图片任务将报错）")
				ok = false
			}
		}
	}
	if p, err := exec.LookPath("bash"); err == nil {
		fmt.Println("✓ bash:", p)
	} else {
		fmt.Println("✗ 未找到 bash")
		ok = false
	}
	if st, err := os.Stat(cfg.Home); err == nil {
		fmt.Printf("✓ 状态目录 %s (mode %o)\n", cfg.Home, st.Mode().Perm())
	}
	home, _ := os.UserHomeDir()
	if data, err := os.ReadFile(filepath.Join(home, ".zshrc")); err == nil && strings.Contains(string(data), wrapperMarker) {
		fmt.Println("✓ zsh 包装已安装")
	} else {
		fmt.Println("· zsh 包装未安装（wen init）")
	}
	if !ok {
		return 1
	}
	fmt.Println("诊断通过。")
	return 0
}

// ---------------- sessions ----------------

func cmdSessions(cwd string) int {
	cfg := loadCfg(cwd)
	entries, err := session.Recent(cfg.Home, cfg.Project(), 10)
	if err != nil || len(entries) == 0 {
		fmt.Println("暂无会话记录。")
		return 0
	}
	for _, e := range entries {
		mark := ""
		if e.Project != cfg.Project() {
			mark = " [其它项目]"
		}
		fmt.Printf("[%s]%s %s → %s · %s\n", relTime(e.TS), mark, e.Goal, e.Status, e.ID)
	}
	return 0
}

// ---------------- log ----------------

func cmdLog(cwd string, args []string) int {
	cfg := loadCfg(cwd)
	raw, replay := false, false
	id := ""
	for _, a := range args {
		switch a {
		case "--raw":
			raw = true
		case "--replay":
			replay = true
		default:
			if !strings.HasPrefix(a, "-") {
				id = a
			}
		}
	}
	var entry session.IndexEntry
	var err error
	if id == "" {
		var entries []session.IndexEntry
		entries, err = session.Recent(cfg.Home, cfg.Project(), 1)
		if err == nil && len(entries) > 0 {
			entry = entries[0]
		} else {
			err = fmt.Errorf("暂无会话记录")
		}
	} else {
		entry, err = session.FindEntry(cfg.Home, id)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	dir, err := session.SessionDir(cfg.Home, entry.ID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "找不到会话目录（可能 --no-audit）:", err)
		return 2
	}
	if replay {
		msgs, err := session.LoadMessages(cfg.Home, entry.ID)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if cfg.APIKey == "" {
			fmt.Fprintln(os.Stderr, "缺少 API key")
			return 5
		}
		cl := llm.New(llm.Config{BaseURL: cfg.Model.BaseURL, APIKey: cfg.APIKey, Model: cfg.Model.Name})
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		resp, err := cl.Chat(ctx, core.ChatRequest{Messages: msgs, ToolChoice: "none", MaxTokens: 512}, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, "重放失败:", err)
			return 5
		}
		fmt.Println(resp.Content)
		return 0
	}
	data, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if raw {
		fmt.Print(string(data))
		return 0
	}
	fmt.Printf("会话 %s · %s · %s\n目标: %s\n\n", entry.ID, entry.TS.Format("15:04:05"), entry.Status, entry.Goal)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		var ev struct {
			Seq     int            `json:"seq"`
			MS      int64          `json:"ms"`
			Kind    string         `json:"kind"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		p := ev.Payload
		str := func(k string) string { s, _ := p[k].(string); return s }
		var desc string
		switch ev.Kind {
		case "task_start":
			desc = "任务开始: " + str("goal")
		case "llm_request":
			desc = fmt.Sprintf("→ 模型请求 round=%v msgs=%v", p["round"], p["messages"])
		case "llm_first_token":
			desc = fmt.Sprintf("首 token %vms", p["ms"])
		case "llm_response":
			desc = fmt.Sprintf("← 模型响应 finish=%v usage=%v", p["finish_reason"], p["usage"])
		case "tool_call":
			desc = fmt.Sprintf("▶ %s %s %v", str("tool"), str("intent"), p["args"])
		case "policy_decision":
			desc = fmt.Sprintf("  风险=%v 执行=%v %v", p["level"], p["execute"], str("reason"))
		case "approval":
			desc = fmt.Sprintf("  审批: %s → execute=%v (%vms)", str("title"), p["execute"], p["wait_ms"])
		case "tool_result":
			desc = fmt.Sprintf("◀ %s ok=%v %s (%vms)", str("tool"), p["ok"], str("summary"), p["duration_ms"])
		case "post_verify":
			desc = fmt.Sprintf("  后置校验: %v", p["detail"])
		case "verify_gate":
			desc = fmt.Sprintf("验证: layer=%v pass=%v %v", p["layer"], p["pass"], str("issue"))
		case "budget_warning":
			desc = "预算: " + str("reason")
		case "loop_detected":
			desc = fmt.Sprintf("循环检测: %v", p)
		case "final":
			desc = "最终[" + str("status") + "]: " + str("answer")
		case "memory_write":
			desc = "记忆+: " + str("content")
		case "error":
			desc = "错误: " + fmt.Sprint(p)
		case "task_end":
			desc = fmt.Sprintf("结束 exit=%v", p["exit_code"])
		default:
			desc = fmt.Sprint(p)
		}
		if len(desc) > 200 {
			desc = desc[:200] + "…"
		}
		fmt.Printf("%6dms  %s\n", ev.MS, desc)
	}
	return 0
}

// ---------------- undo ----------------

func cmdUndo(cwd string, flags input.Flags) int {
	cfg := loadCfg(cwd)
	id := ""
	for _, a := range flags.SubArgs {
		if !strings.HasPrefix(a, "-") {
			id = a
		}
	}
	var entry session.IndexEntry
	if id != "" {
		e, err := session.FindEntry(cfg.Home, id)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		entry = e
	} else {
		entries, _ := session.Recent(cfg.Home, cfg.Project(), 20)
		for _, e := range entries {
			if len(e.Undo) > 0 {
				entry = e
				break
			}
		}
	}
	if len(entry.Undo) == 0 {
		fmt.Println("没有可撤销的变更。")
		return 0
	}

	// prechecks
	type checked struct {
		op  session.UndoOp
		ok  bool
		why string
	}
	var ops []checked
	var plan []string
	for _, op := range entry.Undo {
		c := checked{op: op, ok: true}
		switch op.Kind {
		case "restore_trash":
			if _, err := os.Stat(op.TrashPath); err != nil {
				c.ok, c.why = false, "回收站条目不存在"
			} else if _, err := os.Stat(op.To); err == nil {
				c.ok, c.why = false, "原路径已被占用: "+op.To
			}
		case "restore_blob":
			if _, err := os.Stat(op.BlobPath); err != nil {
				c.ok, c.why = false, "原文 blob 不存在"
			}
		case "reverse_move":
			if _, err := os.Stat(op.From); err != nil {
				c.ok, c.why = false, "移动目标不存在: "+op.From
			} else if _, err := os.Stat(op.To); err == nil {
				c.ok, c.why = false, "原路径已被占用: "+op.To
			}
		case "delete_created":
			if _, err := os.Stat(op.Path); err != nil {
				c.ok, c.why = false, "文件已不存在"
			}
		default:
			c.ok, c.why = false, "未知逆操作类型"
		}
		ops = append(ops, c)
		status := "✓"
		if !c.ok {
			status = "✗ " + c.why
		}
		plan = append(plan, fmt.Sprintf("%s %s", status, op.Desc))
	}
	fmt.Printf("撤销会话 %s 的 %d 项变更:\n%s\n", entry.ID, len(ops), strings.Join(plan, "\n"))

	executable := 0
	for _, c := range ops {
		if c.ok {
			executable++
		}
	}
	if executable == 0 {
		fmt.Println("当前状态与预期不一致，全部拒绝撤销。")
		return 1
	}

	// undo 是用户显式发起的恢复操作：一行 y/N 确认即可（-y 跳过）。
	// 这不是 agent 审批——v0.2 的 agent 链路里没有任何人工询问。
	if !flags.Yes {
		fmt.Printf("确认撤销 %d 项变更（会话 %s）? [y/N] ", executable, entry.ID)
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
		default:
			fmt.Println("已取消。")
			return 1
		}
	}

	failed := 0
	for _, c := range ops {
		if !c.ok {
			fmt.Println("✗ 跳过:", c.op.Desc, "（"+c.why+"）")
			failed++
			continue
		}
		op := c.op
		var err error
		switch op.Kind {
		case "restore_trash":
			err = movePath(op.TrashPath, op.To)
		case "restore_blob":
			var data []byte
			data, err = os.ReadFile(op.BlobPath)
			if err == nil {
				err = atomicWrite(op.To, data)
			}
		case "reverse_move":
			err = movePath(op.From, op.To)
		case "delete_created":
			trash := filepath.Join(cfg.Home, "trash", core.NewID(), fmt.Sprintf("%x", hashStr(op.Path)))
			err = os.MkdirAll(trash, 0o700)
			if err == nil {
				err = movePath(op.Path, filepath.Join(trash, filepath.Base(op.Path)))
			}
		}
		if err != nil {
			fmt.Println("✗", op.Desc, err)
			failed++
		} else {
			fmt.Println("✓", op.Desc)
		}
	}
	if failed > 0 {
		return 1
	}
	fmt.Println("撤销完成。")
	return 0
}

func hashStr(s string) uint64 {
	var h uint64 = 14695981039346656037
	for _, c := range []byte(s) {
		h ^= uint64(c)
		h *= 1099511628211
	}
	return h
}

func movePath(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if err := os.Rename(from, to); err == nil {
		return nil
	}
	// cross-device fallback: copy + remove
	if err := copyPath(from, to); err != nil {
		return err
	}
	return os.RemoveAll(from)
}

func copyPath(from, to string) error {
	st, err := os.Stat(from)
	if err != nil {
		return err
	}
	if st.IsDir() {
		if err := os.MkdirAll(to, st.Mode().Perm()); err != nil {
			return err
		}
		entries, err := os.ReadDir(from)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := copyPath(filepath.Join(from, e.Name()), filepath.Join(to, e.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, data, st.Mode().Perm())
}

func atomicWrite(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".wen-undo-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ---------------- memo ----------------

func cmdMemo(cwd string, args []string) int {
	cfg := loadCfg(cwd)
	action := "ls"
	if len(args) > 0 {
		action = args[0]
	}
	switch action {
	case "ls":
		files := memory.Files(cfg.Home, cfg.Project())
		if len(files) == 0 {
			fmt.Println("暂无记忆。")
			return 0
		}
		for _, f := range files {
			data, _ := os.ReadFile(f)
			n := strings.Count(string(data), "\n")
			fmt.Printf("%s (%d 条)\n", f, n)
		}
		return 0
	case "search":
		query := strings.Join(args[1:], " ")
		hits := memory.Search(cfg.Home, cfg.Project(), memory.Keywords(query), 20)
		if len(hits) == 0 {
			fmt.Println("无命中。")
			return 0
		}
		for _, h := range hits {
			fmt.Printf("%s:%d: %s\n", h.File, h.Line, h.Text)
		}
		return 0
	case "edit":
		global := false
		for _, a := range args[1:] {
			if a == "--global" {
				global = true
			}
		}
		file := filepath.Join(cfg.Home, "memory", core.ProjectSlug(cfg.Project())+".md")
		if global {
			file = filepath.Join(cfg.Home, "memory", "global.md")
		}
		os.MkdirAll(filepath.Dir(file), 0o700)
		if _, err := os.Stat(file); os.IsNotExist(err) {
			os.WriteFile(file, []byte(""), 0o600)
		}
		editor := os.Getenv("EDITOR")
		if editor == "" {
			editor = "vi"
		}
		cmd := exec.Command(editor, file)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "编辑器退出:", err)
			return 1
		}
		return 0
	case "rm":
		kw := strings.Join(args[1:], " ")
		if kw == "" {
			fmt.Fprintln(os.Stderr, "用法: wen memo rm <关键词>")
			return 2
		}
		files := memory.Files(cfg.Home, cfg.Project())
		type match struct {
			file string
			line int
			text string
		}
		var matches []match
		for _, f := range files {
			data, _ := os.ReadFile(f)
			for i, l := range strings.Split(string(data), "\n") {
				if l != "" && strings.Contains(strings.ToLower(l), strings.ToLower(kw)) {
					matches = append(matches, match{f, i + 1, l})
				}
			}
		}
		if len(matches) == 0 {
			fmt.Println("无命中。")
			return 0
		}
		for _, m := range matches {
			fmt.Printf("%s:%d: %s\n", m.file, m.line, m.text)
		}
		fmt.Printf("删除以上 %d 条? [y/N] ", len(matches))
		r := bufio.NewReader(os.Stdin)
		ans, _ := r.ReadString('\n')
		if strings.ToLower(strings.TrimSpace(ans)) != "y" {
			fmt.Println("已取消。")
			return 0
		}
		byFile := map[string]map[int]bool{}
		for _, m := range matches {
			if byFile[m.file] == nil {
				byFile[m.file] = map[int]bool{}
			}
			byFile[m.file][m.line] = true
		}
		for f, lines := range byFile {
			data, _ := os.ReadFile(f)
			var out []string
			for i, l := range strings.Split(string(data), "\n") {
				if !lines[i+1] {
					out = append(out, l)
				}
			}
			os.WriteFile(f, []byte(strings.Join(out, "\n")), 0o600)
		}
		fmt.Println("已删除。")
		return 0
	}
	fmt.Fprintln(os.Stderr, "用法: wen memo [ls|search <词>|edit [--global]|rm <词>]")
	return 2
}

// ---------------- config ----------------

func cmdConfig(cwd string, args []string) int {
	cfg := loadCfg(cwd)
	if len(args) > 0 && args[0] == "edit" {
		editor := os.Getenv("EDITOR")
		if editor == "" {
			editor = "vi"
		}
		path := filepath.Join(cfg.Home, "config.toml")
		cmd := exec.Command(editor, path)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return 1
		}
		return 0
	}
	key := "(未设置)"
	if cfg.APIKey != "" {
		key = cfg.APIKey[:min(6, len(cfg.APIKey))] + "***"
	}
	fmt.Println("# 生效配置（flag > 环境变量 > 项目 .wen.toml(非安全项) > ~/.wen/config.toml > 默认）")
	fmt.Printf("home        = %s\ncwd         = %s\nproject     = %s\n", cfg.Home, cfg.Cwd, cfg.Project())
	fmt.Printf("base_url    = %s\nmodel       = %s\nvision      = %s\napi_key     = %s\n", cfg.Model.BaseURL, cfg.Model.Name, cfg.Model.VisionName, key)
	fmt.Printf("temperature = %.2f\nmax_tokens  = %d\n", cfg.Model.Temperature, cfg.Model.MaxTokens)
	fmt.Printf("budget      = steps %d (soft %d) / %ds / %d tok / ¥%.2f\n", cfg.Budget.MaxSteps, cfg.Budget.SoftSteps, cfg.Budget.MaxSeconds, cfg.Budget.MaxTokens, cfg.Budget.MaxCost)
	fmt.Printf("verify      = %s（v0.2 默认零审批，红线硬编码不可配置）\n", cfg.Verify.Mode)
	fmt.Printf("audit       = %dd / %d 场 / %dMB / trash %dd\n", cfg.Audit.RetainDays, cfg.Audit.MaxSessions, cfg.Audit.MaxMB, cfg.Audit.TrashDays)
	fmt.Println("\n编辑: wen config edit")
	return 0
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ---------------- audit purge ----------------

func cmdAuditPurge(cwd string) int {
	cfg := loadCfg(cwd)
	fmt.Printf("清空 %s 下所有 sessions 与 trash? [y/N] ", cfg.Home)
	r := bufio.NewReader(os.Stdin)
	ans, _ := r.ReadString('\n')
	if strings.ToLower(strings.TrimSpace(ans)) != "y" {
		fmt.Println("已取消。")
		return 0
	}
	n := 0
	for _, sub := range []string{"sessions", "trash"} {
		root := filepath.Join(cfg.Home, sub)
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err == nil {
				n++
			}
		}
	}
	fmt.Printf("已清理 %d 个目录。\n", n)
	return 0
}

