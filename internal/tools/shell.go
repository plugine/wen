package tools

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mvdan.cc/sh/v3/syntax"

	"wen/internal/core"
)

// shellTool is the workhorse: bash -c with pipefail, sanitized env,
// /dev/null stdin, process-group cleanup and mv/cp post-verification.
type shellTool struct{ r *Registry }

func (t *shellTool) Name() string { return "shell" }

func (t *shellTool) Schema() core.FuncSchema {
	return core.FuncSchema{
		Name: "shell",
		Description: "执行 bash 命令（pipefail、无交互、超时杀进程组）。非0退出不致命，输出回喂供自纠。" +
			"命令已在任务目录执行，无需 cd；换目录用 cwd 参数。" +
			"探查、执行、校验可用 && 拼成一条；破坏性操作合并为一次调用，intent 写清数量。" +
			"改单个文件内容优先 edit/write、删除优先 delete（均可 undo）。",
		Parameters: objParams(map[string]any{
			"command":    strProp("bash 命令"),
			"timeout_ms": intProp("默认20000，上限120000"),
			"cwd":        strProp("工作目录，默认任务目录"),
		}, "command"),
	}
}

func (t *shellTool) Run(ctx context.Context, args map[string]any) core.ToolResult {
	start := time.Now()
	o := t.r.o
	command := argString(args, "command")
	if strings.TrimSpace(command) == "" {
		return stamp(start, failf("缺少 command 参数"))
	}
	timeoutMS := argInt(args, "timeout_ms", o.ShellTimeoutMS)
	if timeoutMS <= 0 {
		timeoutMS = o.ShellTimeoutMS
	}
	if timeoutMS > 120000 {
		timeoutMS = 120000
	}
	cwd := o.Cwd
	if c := argString(args, "cwd"); c != "" {
		cwd = resolvePath(o.Cwd, c)
	}

	res := t.exec(ctx, command, cwd, timeoutMS)

	// 后置校验（design §4.6.4 第 1 层）：简单 mv/cp 执行后 stat 两端。
	// 仅在命令真正跑完（非启动失败/超时）时校验。
	if res.OK {
		if v := parseMoveCopy(command); v != nil {
			note, changes, ok := v.verify(cwd)
			res.Data = strings.TrimRight(res.Data, "\n") + "\n" + note
			// 仅 mv 且校验通过时记录 move change（wen undo 反向移动的依据）；cp 不记。
			if ok && len(changes) > 0 {
				res.Meta["changes"] = changes
			}
			if !ok {
				res.OK = false
				res.Error = "mv/cp 后置校验失败：" + note
				res.Summary = "命令已执行但后置校验不一致，见 data"
			}
		}
	}
	return stamp(start, res)
}

// exec runs the command and builds the base result (before mv/cp checks).
func (t *shellTool) exec(ctx context.Context, command, cwd string, timeoutMS int) core.ToolResult {
	o := t.r.o
	bash, err := exec.LookPath("bash")
	if err != nil {
		bash = "/bin/bash"
	}
	shellArgs := []string{"-c", "set -o pipefail\n" + command}
	if o.LoginShell {
		shellArgs = []string{"-lc", "set -o pipefail\n" + command}
	}
	cmd := exec.Command(bash, shellArgs...)
	cmd.Dir = cwd
	cmd.Env = sanitizedEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// stdin 接 /dev/null，防止交互卡死。
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		return fail("打开 /dev/null 失败", err)
	}
	defer devNull.Close()
	cmd.Stdin = devNull

	// stdout/stderr 共用同一管道写端，保留交错顺序。
	pr, pw, err := os.Pipe()
	if err != nil {
		return fail("创建输出管道失败", err)
	}
	cmd.Stdout, cmd.Stderr = pw, pw

	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return fail("命令启动失败", err)
	}
	pw.Close() // 父进程不再持有写端
	pid := cmd.Process.Pid

	var buf bytes.Buffer
	copyDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, pr)
		close(copyDone)
	}()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()

	timedOut, canceled := false, false
	select {
	case <-waitCh:
		// 正常结束
	case <-runCtx.Done():
		timedOut = runCtx.Err() == context.DeadlineExceeded
		canceled = !timedOut
		// kill(-pgid, SIGTERM) → 200ms 后 SIGKILL，不留孤儿。
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		select {
		case <-waitCh:
		case <-time.After(200 * time.Millisecond):
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			<-waitCh
		}
	}
	// 进程已退出；关闭读端以解除拷贝 goroutine 可能的阻塞（孤儿子进程持写端的极端情况）。
	pr.Close()
	<-copyDone

	out := buf.String()
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}

	text, truncated, blob := t.r.Truncate(out)
	meta := map[string]any{
		"exit_code": exitCode,
		"truncated": truncated,
	}
	if blob != "" {
		meta["blob"] = blob
	}
	data := text
	if out == "" {
		data = "(无输出)"
	}

	if timedOut || canceled {
		reason := fmt.Sprintf("命令超时（%dms），已终止进程组", timeoutMS)
		if canceled {
			reason = "上下文取消，已终止进程组"
		}
		meta["timeout"] = timedOut
		return core.ToolResult{
			OK:      false,
			Summary: reason,
			Data:    data,
			Error:   reason,
			Meta:    meta,
		}
	}

	// 非 0 退出不算致命错误：OK=true，让模型看输出自纠。
	summary := fmt.Sprintf("exit %d，输出 %d 字节", exitCode, len(out))
	if exitCode != 0 {
		summary = fmt.Sprintf("exit %d（命令失败，输出见 data，请据此自纠）", exitCode)
	}
	return core.ToolResult{OK: true, Summary: summary, Data: data, Meta: meta}
}

// sanitizedEnv overrides pager/color/interactive variables on os.Environ().
// Existing entries for these keys are removed first: duplicated keys have
// implementation-defined precedence in child processes.
func sanitizedEnv() []string {
	overrides := map[string]string{
		"PAGER":              "cat",
		"GIT_PAGER":          "cat",
		"NO_COLOR":           "1",
		"TERM":               "dumb",
		"CI":                 "1",
		"DEBIAN_FRONTEND":    "noninteractive",
	}
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, kv := range os.Environ() {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if _, hit := overrides[key]; hit {
			continue
		}
		env = append(env, kv)
	}
	for k, v := range overrides {
		env = append(env, k+"="+v)
	}
	return env
}

// ---- mv/cp post-verification (design §4.6.4 layer 1) ----

type moveCopy struct {
	op       string // "mv" | "cp"
	src, dst string // raw operands, resolved against the shell cwd later
}

// parseMoveCopy recognizes a *simple* single `mv a b` / `cp a b` command
// (plain flags allowed) via the sh syntax AST. Anything dynamic or
// compound returns nil: verification is best-effort, never a guess.
func parseMoveCopy(command string) *moveCopy {
	f, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(f.Stmts) != 1 {
		return nil
	}
	st := f.Stmts[0]
	if st.Negated || st.Background || st.Coprocess || len(st.Redirs) > 0 {
		return nil
	}
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) > 0 || len(call.Args) == 0 {
		return nil
	}
	op := filepath.Base(litWord(call.Args[0]))
	if op != "mv" && op != "cp" {
		return nil
	}
	var operands []string
	endFlags := false
	for _, w := range call.Args[1:] {
		s, ok := litWordOK(w)
		if !ok {
			return nil // 变量/通配/命令替换等动态词，放弃校验
		}
		if !endFlags && s == "--" {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(s, "-") && s != "-" {
			// -t/--target-directory 改变操作数语义，放弃校验。
			if s == "-t" || strings.HasPrefix(s, "--target-directory") {
				return nil
			}
			continue // 普通 flag（-f -r -a -v …）
		}
		operands = append(operands, s)
	}
	if len(operands) != 2 {
		return nil
	}
	return &moveCopy{op: op, src: operands[0], dst: operands[1]}
}

// litWord returns the literal value of a word, "" when non-literal.
func litWord(w *syntax.Word) string {
	s, _ := litWordOK(w)
	return s
}

// litWordOK accepts plain literals and quotes without expansion.
func litWordOK(w *syntax.Word) (string, bool) {
	var sb strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			sb.WriteString(p.Value)
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false
			}
			sb.WriteString(p.Value)
		case *syntax.DblQuoted:
			if p.Dollar {
				return "", false
			}
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				sb.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return sb.String(), true
}

// verify stats both ends after execution and reports the conclusion.
func (v *moveCopy) verify(cwd string) (note string, changes []core.Change, ok bool) {
	src := resolvePath(cwd, v.src)
	dst := resolvePath(cwd, v.dst)
	// 目标已存在且是目录时，实际落点是 dst/basename(src)。
	if st, err := os.Stat(dst); err == nil && st.IsDir() {
		dst = filepath.Join(dst, filepath.Base(src))
	}
	_, srcErr := os.Lstat(src)
	_, dstErr := os.Lstat(dst)
	srcExists, dstExists := srcErr == nil, dstErr == nil

	if v.op == "mv" {
		ok = !srcExists && dstExists
		if ok {
			note = fmt.Sprintf("[后置校验] mv 通过：源 %s 已消失，目标 %s 存在", src, dst)
		} else {
			note = fmt.Sprintf("[后置校验] mv 不一致：源 %s 存在=%v（应消失），目标 %s 存在=%v（应存在）",
				src, srcExists, dst, dstExists)
		}
		changes = []core.Change{{Kind: "move", Path: dst, From: src}}
	} else {
		ok = srcExists && dstExists
		if ok {
			note = fmt.Sprintf("[后置校验] cp 通过：源 %s 与目标 %s 均存在", src, dst)
		} else {
			note = fmt.Sprintf("[后置校验] cp 不一致：源 %s 存在=%v，目标 %s 存在=%v（两端都应存在）",
				src, srcExists, dst, dstExists)
		}
		// cp 不记 change（undo 无需反向操作）。
	}
	return note, changes, ok
}
