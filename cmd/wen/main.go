// wen —— 轻量级极速 Terminal Agent（design-fast.md v0.2：信任模型，零审批）
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"wen/internal/agent"
	"wen/internal/audit"
	"wen/internal/config"
	"wen/internal/core"
	"wen/internal/input"
	"wen/internal/llm"
	"wen/internal/policy"
	"wen/internal/tools"
	"wen/internal/ui"
)

const version = "wen v0.2.0"

const helpText = `wen —— 一句话，直接办完。

用法:
  wen <自然语言任务>          例: wen 这里有多少个文件
  wen                        进入交互模式（元字符 100% 安全，推荐）
  cat err.log | wen 这什么错  stdin 作为证据
  wen -- <任意文本>           强制按自然语言处理

flag（只能出现在任务文本之前）:
  -y, --yes        已废弃（no-op）：wen 默认不询问，仅三条灾难红线不可绕过
  -n, --dry-run    只读任务：write/edit/delete 被禁用；shell 为提示性约束
  -c, --continue   载入上一场会话完整消息尾部
  -m, --model X    覆盖模型
  --json           机器可读输出
  -v, --verbose    每个工具调用打印一行日志
  --no-audit       本次不落盘审计（仍写极简会话索引行）
  --max-steps N    覆盖步数预算（默认 12）
  --timeout N      覆盖墙钟预算（秒，默认 60）

子命令:
  wen init         安装 shell 包装 + 引导凭据
  wen doctor       诊断配置/凭据/模型连通性
  wen sessions     最近会话
  wen log [id]     审计时间线（--raw / --replay）
  wen undo [id]    撤销上一场变更
  wen memo         记忆管理（ls/search/edit/rm）
  wen config       查看配置（config edit 编辑）
  wen version      版本

退出码: 0 成功 / 1 失败 / 2 用法错误 / 4 预算耗尽 / 5 网络鉴权 / 130 中断
`

func main() {
	os.Exit(run())
}

func run() (exitCode int) {
	argv := os.Args[1:]
	flags, nl, err := input.ParseArgs(argv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "用法错误:", err)
		return 2
	}
	if flags.Help {
		fmt.Print(helpText)
		return 0
	}
	if flags.Subcommand == "version" {
		fmt.Println(version)
		return 0
	}

	cwd, _ := os.Getwd()

	// subcommands that don't need a full agent setup
	switch flags.Subcommand {
	case "init":
		return cmdInit(cwd, flags)
	case "doctor":
		return cmdDoctor(cwd)
	case "sessions":
		return cmdSessions(cwd)
	case "log":
		return cmdLog(cwd, flags.SubArgs)
	case "undo":
		return cmdUndo(cwd, flags)
	case "memo":
		return cmdMemo(cwd, flags.SubArgs)
	case "config":
		return cmdConfig(cwd, flags.SubArgs)
	case "audit":
		return cmdAuditPurge(cwd)
	}

	// ---- natural language task ----
	// Config loading overlaps stdin reading and @file expansion.
	type cfgResult struct {
		cfg config.Config
		err error
	}
	cfgCh := make(chan cfgResult, 1)
	go func() {
		c, err := config.Load(cwd)
		cfgCh <- cfgResult{c, err}
	}()

	stdinIsTTY := term.IsTerminal(int(os.Stdin.Fd()))
	var stdinData []byte
	if !stdinIsTTY {
		stdinData, _ = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	}
	in, err := input.Build(cwd, nl, stdinData)
	if err != nil {
		fmt.Fprintln(os.Stderr, "输入错误:", err)
		return 2
	}

	cr := <-cfgCh
	if cr.err != nil {
		fmt.Fprintln(os.Stderr, "配置错误:", cr.err)
		return 2
	}
	cfg := cr.cfg
	// flags.Yes 是 no-op（v0.2 默认不询问），仅为兼容保留解析。
	if flags.Model != "" {
		cfg.Model.Name = flags.Model
	}

	// bare interactive REPL: TTY stdin, no task text
	if in.Task == "" && stdinIsTTY && !flags.JSON {
		return runREPL(cfg, flags, in)
	}
	if in.Task == "" {
		fmt.Fprintln(os.Stderr, "用法错误: 没有任务文本。wen --help 查看用法")
		return 2
	}
	if cfg.APIKey == "" {
		fmt.Fprintln(os.Stderr, "缺少 API key: 设置 WEN_API_KEY 或运行 wen init（写入 ~/.wen/credentials）")
		return 5
	}

	out := runOneTask(cfg, flags, in, nil)
	return out.ExitCode
}

// sharedDeps holds everything reusable across REPL iterations.
type sharedDeps struct {
	cfg   config.Config
	flags input.Flags
	llm   *llm.Client
	tools *tools.Registry
	pol   *policy.Engine
	ui    *ui.UI
}

func buildDeps(cfg config.Config, flags input.Flags, sessionID string) (sharedDeps, core.Recorder, error) {
	plain := flags.JSON || !term.IsTerminal(int(os.Stdout.Fd())) || os.Getenv("TERM") == "dumb" || os.Getenv("NO_COLOR") != ""
	u := ui.New(os.Stdout, plain)
	rec, err := audit.NewRecorder(cfg.Home, sessionID, flags.NoAudit)
	if err != nil {
		return sharedDeps{}, nil, err
	}
	cl := llm.New(llm.Config{
		BaseURL: cfg.Model.BaseURL, APIKey: cfg.APIKey,
		Model: cfg.Model.Name, VisionModel: cfg.Model.VisionName,
	})
	reg := tools.NewRegistry(tools.Options{
		Cwd: cfg.Cwd, GitRoot: cfg.GitRoot, Home: cfg.Home,
		SessionID: sessionID, Rec: rec,
		ShellTimeoutMS: cfg.Tools.ShellTimeoutMS, OutputLimitKB: cfg.Tools.OutputLimitKB,
		LoginShell: cfg.Tools.LoginShell, DryRun: flags.DryRun,
	})
	pol := policy.New(policy.Options{Cwd: cfg.Cwd, GitRoot: cfg.GitRoot})
	return sharedDeps{cfg: cfg, flags: flags, llm: cl, tools: reg, pol: pol, ui: u}, rec, nil
}

func runOneTask(cfg config.Config, flags input.Flags, in input.Input, shared *sharedDeps) agent.Outcome {
	sessionID := core.NewID()
	var sd sharedDeps
	var rec core.Recorder
	if shared != nil {
		sd = *shared
		// fresh recorder per task; reuse hot llm connection / ui
		r, err := audit.NewRecorder(cfg.Home, sessionID, flags.NoAudit)
		if err != nil {
			fmt.Fprintln(os.Stderr, "审计初始化失败:", err)
			return agent.Outcome{ExitCode: 1, Status: "error", Answer: err.Error()}
		}
		rec = r
		sd.tools = tools.NewRegistry(tools.Options{
			Cwd: cfg.Cwd, GitRoot: cfg.GitRoot, Home: cfg.Home,
			SessionID: sessionID, Rec: rec,
			ShellTimeoutMS: cfg.Tools.ShellTimeoutMS, OutputLimitKB: cfg.Tools.OutputLimitKB,
			LoginShell: cfg.Tools.LoginShell, DryRun: flags.DryRun,
		})
	} else {
		var err error
		sd, rec, err = buildDeps(cfg, flags, sessionID)
		if err != nil {
			fmt.Fprintln(os.Stderr, "初始化失败:", err)
			return agent.Outcome{ExitCode: 1, Status: "error", Answer: err.Error()}
		}
		go sd.llm.PreConnect(context.Background())
	}

	// terminal safety net
	defer sd.ui.Restore()
	defer func() {
		if r := recover(); r != nil {
			sd.ui.Stop()
			sd.ui.Restore()
			fmt.Fprintf(os.Stderr, "\n内部错误: %v（审计: wen log %s）\n", r, sessionID)
			rec.Event("error", map[string]any{"panic": fmt.Sprint(r)})
			rec.Flush(100 * time.Millisecond)
			os.Exit(1)
		}
	}()

	// signals: first SIGINT cancels; second within 1s exits 130
	wall := cfg.Budget.MaxSeconds
	if flags.Timeout > 0 {
		wall = int(flags.Timeout.Seconds())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(wall+10)*time.Second)
	defer cancel()
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	var lastInt time.Time
	go func() {
		for range sigCh {
			if time.Since(lastInt) < time.Second {
				sd.ui.Restore()
				os.Exit(130)
			}
			lastInt = time.Now()
			cancel()
		}
	}()

	// attachments → inline files / images
	var files []agent.InlineFile
	var images []core.Image
	for _, a := range in.Attachments {
		if a.Image != nil {
			images = append(images, *a.Image)
		} else {
			files = append(files, agent.InlineFile{Path: a.Path, Content: a.Content})
		}
	}
	if len(images) > 0 && cfg.Model.VisionName == "" {
		fmt.Fprintln(os.Stderr, "任务含图片但未配置 vision 模型：请在 ~/.wen/config.toml 设置 [model] vision_name（如 qwen3-vl-plus）")
		return agent.Outcome{ExitCode: 2, Status: "error"}
	}

	task := agent.Task{
		Text: in.Task, StdinEvidence: in.StdinEvidence,
		InlineFiles: files, Images: images,
		Continue: flags.Continue, DryRun: flags.DryRun, ModelOverride: flags.Model,
		MaxSteps: flags.MaxSteps, Timeout: flags.Timeout,
		JSON: flags.JSON, Verbose: flags.Verbose, ShellHint: in.ShellHint,
	}
	deps := agent.Deps{Cfg: cfg, LLM: sd.llm, Tools: sd.tools, Policy: sd.pol, UI: sd.ui, Rec: rec}

	if !flags.JSON {
		sd.ui.StartSpinner()
	}
	out := agent.Run(ctx, deps, task)
	sd.ui.Stop()

	printOutcome(sd.ui, out, flags, in)
	return out
}

func printOutcome(u *ui.UI, out agent.Outcome, flags input.Flags, in input.Input) {
	if flags.JSON {
		j := map[string]any{
			"status": out.Status, "result": out.Answer, "exit_code": out.ExitCode,
			"usage": out.Usage, "cost": out.Cost, "cost_known": out.CostKnown,
			"audit_id": out.SessionID, "duration_ms": out.DurationMS,
			"steps": out.Steps, "tools": out.ToolCount, "model": out.Model,
			"changes": out.Changes,
		}
		b, _ := json.Marshal(j)
		fmt.Println(string(b))
		return
	}
	if out.Answer != "" {
		u.Println(u.RenderFinal(out.Answer))
	}
	// footer
	costStr := "—"
	if out.CostKnown {
		costStr = fmt.Sprintf("¥%.4f", out.Cost)
	}
	tokStr := fmt.Sprintf("%.1fk tok", float64(out.Usage.Total())/1000)
	footer := fmt.Sprintf("%.1fs · %d tools · %s · %s · wen log %s",
		float64(out.DurationMS)/1000, out.ToolCount, tokStr, costStr, out.SessionID)
	if out.MemoryAdded > 0 {
		footer += fmt.Sprintf(" · +%d 记忆", out.MemoryAdded)
	}
	u.Footer(footer)
	if len(out.Changes) > 0 {
		kinds := map[string]int{}
		for _, c := range out.Changes {
			kinds[c.Kind]++
		}
		var parts []string
		for k, n := range kinds {
			parts = append(parts, fmt.Sprintf("%d %s", n, zhKind(k)))
		}
		u.Footer(fmt.Sprintf("变更: %s（wen undo %s）", strings.Join(parts, " / "), out.SessionID))
	}
	if in.ShellHint {
		u.Footer("复杂符号建议用裸 wen 交互模式（shell 可能已展开 */! 等元字符）")
	}
}

func zhKind(k string) string {
	switch k {
	case "delete":
		return "删除"
	case "create":
		return "新建"
	case "overwrite":
		return "覆盖"
	case "append":
		return "追加"
	case "edit":
		return "修改"
	case "move":
		return "移动"
	}
	return k
}

// runREPL: bare `wen` in a TTY. Raw line reading bypasses shell parsing.
func runREPL(cfg config.Config, flags input.Flags, base input.Input) int {
	if cfg.APIKey == "" {
		fmt.Fprintln(os.Stderr, "缺少 API key: 设置 WEN_API_KEY 或运行 wen init")
		return 5
	}
	sd, _, err := buildDeps(cfg, flags, core.NewID())
	if err != nil {
		fmt.Fprintln(os.Stderr, "初始化失败:", err)
		return 1
	}
	go sd.llm.PreConnect(context.Background())
	defer sd.ui.Restore()

	fmt.Println(version + " · 交互模式（exit 退出，行尾 \\ 续行，元字符安全）")
	t := term.NewTerminal(struct {
		io.Reader
		io.Writer
	}{os.Stdin, os.Stdout}, "wen> ")
	var pending string
	lastCode := 0
	for {
		line, err := t.ReadLine()
		if err != nil {
			fmt.Println()
			return lastCode
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if pending != "" {
			line = pending + " " + line
			pending = ""
		}
		if strings.HasSuffix(line, "\\") {
			pending = strings.TrimSuffix(line, "\\")
			continue
		}
		switch line {
		case "exit", "quit", "q":
			return lastCode
		case "help", "?":
			fmt.Print(helpText)
			continue
		}
		in, _ := input.Build(cfg.Cwd, strings.Fields(line), nil)
		// keep raw line as task (Fields only used for @file detection)
		in.Task = line
		if in.Task == "" {
			continue
		}
		out := runOneTask(cfg, flags, in, &sd)
		lastCode = out.ExitCode
	}
}
