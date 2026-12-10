// Package policy is wen v0.2's redline gate (design-fast.md §2) — the
// ONLY policy. Three redline families are refused outright and fed back
// to the model; everything else is trusted and executed:
//
//	R1  recursive rm / delete targeting /, /*, $HOME, cwd itself, .git
//	R2  sudo / su (any form)
//	R3  chmod / chown with mode 777
//
// No risk levels, no whitelist, no categories, no human approval.
// Parse failures EXECUTE (rule "trusted_parse_error"): the gate is a
// seatbelt against model mistakes, not an adversary boundary (pi stance).
// Check is pure string/AST work, budget ≤2ms, no I/O beyond path math.
package policy

import (
	"os"
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"wen/internal/core"
)

// Options configures the gate. Cwd defines "cwd itself" for R1.
type Options struct {
	Cwd, GitRoot string
}

// Engine is the redline gate. Create with New. Safe for concurrent use
// (immutable after construction).
type Engine struct {
	cwd     string
	gitRoot string
	home    string
}

// New builds a gate, normalizing Cwd and reading HOME.
func New(o Options) *Engine {
	cwd := o.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	cwd, _ = filepath.Abs(cwd)
	gitRoot := o.GitRoot
	if gitRoot != "" {
		gitRoot, _ = filepath.Abs(gitRoot)
	}
	return &Engine{cwd: filepath.Clean(cwd), gitRoot: gitRoot, home: homeDir()}
}

// Check gates one pending tool call. structured tools other than delete
// are always trusted; shell is parsed and matched against the three
// redline families only.
func (e *Engine) Check(tool string, args map[string]any) core.Verdict {
	switch tool {
	case "shell":
		return e.checkShell(argString(args, "command"))
	case "delete":
		return e.checkDelete(args)
	default:
		return core.Verdict{Execute: true, Rule: "trusted"}
	}
}

func trusted(rule string) core.Verdict {
	return core.Verdict{Execute: true, Rule: rule}
}

func refuse(rule, reason string) core.Verdict {
	return core.Verdict{Execute: false, Rule: rule, Refusal: "红线拒绝: " + reason}
}

// ---------------------------------------------------------------------------
// shell
// ---------------------------------------------------------------------------

func (e *Engine) checkShell(cmd string) core.Verdict {
	if strings.TrimSpace(cmd) == "" {
		return trusted("trusted_empty")
	}
	f, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil {
		// v0.2: unparseable → trust (v0.1 failed closed; the gate is a
		// seatbelt, not a security boundary). Audit keeps the rule name.
		return trusted("trusted_parse_error")
	}
	return e.walk(f, 0)
}

// walk visits every command node (pipelines, &&/||, subshells, command
// substitutions included) and returns the first redline hit.
func (e *Engine) walk(root syntax.Node, depth int) core.Verdict {
	hit := trusted("trusted")
	syntax.Walk(root, func(n syntax.Node) bool {
		if !hit.Execute {
			return false // already refused; stop walking
		}
		c, ok := n.(*syntax.CallExpr)
		if !ok || len(c.Args) == 0 {
			return true
		}
		args := make([]string, 0, len(c.Args))
		for _, w := range c.Args {
			args = append(args, e.wordText(w))
		}
		if v := e.command(args[0], args[1:], depth); !v.Execute {
			hit = v
			return false
		}
		return true
	})
	return hit
}

// command matches one simple command against the three families and
// unwraps the few wrappers that could hide them (eval, sh -c, exec, env,
// xargs, timeout/nohup/nice/time). Everything else is trusted.
func (e *Engine) command(rawName string, args []string, depth int) core.Verdict {
	name := filepath.Base(rawName)
	switch name {
	case "sudo", "su":
		return refuse("privilege", "sudo/su 提权被禁止。请用无特权方案完成任务")

	case "rm":
		if v := e.rm(args); !v.Execute {
			return v
		}

	case "chmod", "chown":
		if mode := firstPositional(args); mode == "777" || mode == "0777" {
			return refuse("chmod_777", "chmod/chown 777 被禁止。请用更小的权限位（如 755/644）")
		}

	// wrappers: look through them so red lines cannot hide inside.
	case "eval":
		return e.embedded(strings.Join(args, " "), depth+1)
	case "exec":
		if len(args) > 0 {
			return e.command(args[0], args[1:], depth)
		}
	case "env":
		if inner := envInner(args); len(inner) > 0 {
			return e.command(inner[0], inner[1:], depth)
		}
	case "command":
		if inner := skipFlags(args); len(inner) > 0 {
			return e.command(inner[0], inner[1:], depth)
		}
	case "xargs":
		if inner := xargsInner(args); len(inner) > 0 {
			return e.command(inner[0], inner[1:], depth)
		}
	case "nohup", "time", "nice", "ionice", "stdbuf":
		if inner := skipFlags(args); len(inner) > 0 {
			return e.command(inner[0], inner[1:], depth)
		}
	case "timeout":
		inner := skipFlags(args)
		if len(inner) > 1 {
			return e.command(inner[1], inner[2:], depth) // first positional is the duration
		}
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "mksh", "fish":
		if src, ok := dashCSource(args); ok {
			return e.embedded(src, depth+1)
		}
	}
	return trusted("trusted")
}

// embedded analyzes an embedded shell source (eval / sh -c). Depth is
// capped; beyond the cap, trust (seatbelt, not boundary).
func (e *Engine) embedded(src string, depth int) core.Verdict {
	if depth > 3 {
		return trusted("trusted_nested_depth")
	}
	f, err := syntax.NewParser().Parse(strings.NewReader(src), "")
	if err != nil {
		return trusted("trusted_nested_parse_error")
	}
	return e.walk(f, depth)
}

// rm refuses recursive deletion of /, /*, $HOME itself, cwd itself, .git.
// Ordinary subdirectory wipes (rm -rf node_modules) are trusted.
func (e *Engine) rm(args []string) core.Verdict {
	recursive := false
	endFlags := false
	var targets []string
	for _, a := range args {
		if !endFlags && a == "--" {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(a, "-") && a != "-" {
			if a == "--recursive" || (!strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "rR")) {
				recursive = true
			}
			continue
		}
		targets = append(targets, a)
	}
	if !recursive {
		return trusted("trusted")
	}
	for _, t := range targets {
		exp := e.expandVars(t)
		abs := e.absolutize(t)
		switch {
		case isRootish(exp):
			return refuse("rm_catastrophic", "递归删除根目录 ("+t+") 属于灾难操作。请改用 delete 工具删除具体文件（可 undo）")
		case e.home != "" && abs == e.home:
			return refuse("rm_catastrophic", "递归删除用户主目录 ("+t+") 属于灾难操作。请改用 delete 工具删除具体文件（可 undo）")
		case abs == e.cwd:
			return refuse("rm_catastrophic", "递归删除当前工作目录本身 ("+t+") 属于灾难操作。请删除具体子路径，或改用 delete 工具（可 undo）")
		case isDotGit(abs):
			return refuse("rm_catastrophic", "删除 .git 目录 ("+t+") 会摧毁版本历史。请改用其他方案")
		}
	}
	return trusted("trusted")
}

// ---------------------------------------------------------------------------
// delete tool
// ---------------------------------------------------------------------------

// checkDelete applies the same R1 family to the structured delete tool
// (recursive wipes of root/home/cwd/.git). Everything else — including
// outside-cwd paths — is trusted; the trash keeps it recoverable.
func (e *Engine) checkDelete(args map[string]any) core.Verdict {
	recursive := argBool(args, "recursive")
	rawPaths := argStrings(args, "paths")
	var abs []string
	for _, raw := range rawPaths {
		a := e.absolutize(raw)
		abs = append(abs, a)
		if !recursive {
			continue
		}
		exp := e.expandVars(raw)
		switch {
		case isRootish(exp):
			return refuse("rm_catastrophic", "递归删除根目录 ("+raw+") 属于灾难操作")
		case e.home != "" && a == e.home:
			return refuse("rm_catastrophic", "递归删除用户主目录 ("+raw+") 属于灾难操作")
		case a == e.cwd:
			return refuse("rm_catastrophic", "递归删除当前工作目录本身 ("+raw+") 属于灾难操作")
		case isDotGit(a):
			return refuse("rm_catastrophic", "删除 .git 目录 ("+raw+") 会摧毁版本历史")
		}
	}
	return core.Verdict{Execute: true, Rule: "trusted", Paths: abs}
}

// ---------------------------------------------------------------------------
// path & word helpers
// ---------------------------------------------------------------------------

func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return filepath.Clean(h)
	}
	if h := os.Getenv("HOME"); h != "" {
		return filepath.Clean(h)
	}
	return ""
}

// expandVars best-effort expands ~ and $HOME/${HOME} in a raw path.
func (e *Engine) expandVars(s string) string {
	if s == "~" {
		return e.home
	}
	if strings.HasPrefix(s, "~/") {
		return filepath.Join(e.home, s[2:])
	}
	if e.home != "" {
		s = strings.ReplaceAll(s, "${HOME}", e.home)
		s = strings.ReplaceAll(s, "$HOME", e.home)
	}
	return s
}

// absolutize expands ~/$HOME and joins relative paths onto cwd. No glob
// reduction: `rm -rf ./*` (everything INSIDE cwd) must not be mistaken
// for cwd itself. Unexpandable parts stay literal (trust: no
// dynamic-path escalation in v0.2).
func (e *Engine) absolutize(raw string) string {
	s := e.expandVars(raw)
	if s == "" {
		s = "."
	}
	if !filepath.IsAbs(s) {
		s = filepath.Join(e.cwd, s)
	}
	return filepath.Clean(s)
}

// isRootish matches "/" and "/*" (root and everything directly under it).
func isRootish(expanded string) bool {
	return filepath.Clean(expanded) == "/" || expanded == "/*"
}

// isDotGit matches the .git directory itself or anything inside it.
func isDotGit(abs string) bool {
	return filepath.Base(abs) == ".git" || strings.Contains(abs, string(filepath.Separator)+".git"+string(filepath.Separator))
}

// wordText renders a word to a best-effort string: literals and quotes
// unwrapped, $HOME expanded, other expansions become dynamic markers.
func (e *Engine) wordText(w *syntax.Word) string {
	if w == nil {
		return ""
	}
	var sb strings.Builder
	for _, p := range w.Parts {
		sb.WriteString(e.partText(p))
	}
	return sb.String()
}

func (e *Engine) partText(p syntax.WordPart) string {
	switch v := p.(type) {
	case *syntax.Lit:
		return unescape(v.Value)
	case *syntax.SglQuoted:
		return v.Value
	case *syntax.DblQuoted:
		var sb strings.Builder
		for _, part := range v.Parts {
			sb.WriteString(e.partText(part))
		}
		return sb.String()
	case *syntax.ParamExp:
		if v.Param != nil && v.Param.Value == "HOME" && v.Exp == nil && v.Index == nil && v.Repl == nil && v.Slice == nil && e.home != "" {
			return e.home
		}
		if v.Param != nil {
			return "${" + v.Param.Value + "}"
		}
		return "$(...)"
	case *syntax.CmdSubst:
		return "$(...)" // inner commands are analyzed separately by Walk
	case *syntax.ArithmExp:
		return "$((...))"
	case *syntax.ProcSubst:
		return "(...)"
	case *syntax.ExtGlob:
		if v.Pattern != nil {
			return v.Pattern.Value
		}
		return ""
	default:
		return ""
	}
}

// unescape removes shell backslash escapes (\; → ;, "\ " → " ").
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// ---------------------------------------------------------------------------
// flag helpers (compact versions of the v0.1 analyzers' utilities)
// ---------------------------------------------------------------------------

// firstPositional returns the first non-flag argument ("" when none).
func firstPositional(args []string) string {
	endFlags := false
	for _, a := range args {
		if !endFlags && a == "--" {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(a, "-") && a != "-" {
			continue
		}
		return a
	}
	return ""
}

// skipFlags drops flags from args (values of unknown flags are kept;
// wrappers only need the command name, so over-keeping is safe: an
// unknown positional simply fails to match a redline family).
func skipFlags(args []string) []string {
	var out []string
	endFlags := false
	for _, a := range args {
		if !endFlags && a == "--" {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(a, "-") && a != "-" {
			continue
		}
		out = append(out, a)
	}
	return out
}

// envInner skips env options and VAR=value assignments.
func envInner(args []string) []string {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "-u" || a == "--unset" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		if strings.Contains(a, "=") && !strings.HasPrefix(a, "=") {
			i++
			continue
		}
		return args[i:]
	}
	return nil
}

// xargsInner extracts the command xargs will run (skipping value flags).
func xargsInner(args []string) []string {
	valueFlags := map[string]bool{
		"-n": true, "-P": true, "-s": true, "-d": true, "-I": true,
		"-a": true, "-L": true, "-S": true,
		"--max-args": true, "--max-procs": true, "--max-chars": true,
		"--delimiter": true, "--replace": true, "--arg-file": true,
		"--max-lines": true, "--process-slot-var": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return args[i+1:]
		}
		if !strings.HasPrefix(a, "-") {
			return args[i:]
		}
		if valueFlags[a] && !strings.Contains(a, "=") {
			i++
		}
	}
	return nil
}

// dashCSource finds the source string of `sh -c "…"` (incl. clusters -lc).
func dashCSource(args []string) (string, bool) {
	for i, a := range args {
		if a == "--" {
			break
		}
		if a == "-c" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a[1:], "c")) {
			if i+1 < len(args) {
				return args[i+1], true
			}
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// arg helpers (tools receive decoded JSON args)
// ---------------------------------------------------------------------------

func argString(args map[string]any, k string) string {
	if s, ok := args[k].(string); ok {
		return s
	}
	return ""
}

func argBool(args map[string]any, k string) bool {
	if b, ok := args[k].(bool); ok {
		return b
	}
	return false
}

func argStrings(args map[string]any, k string) []string {
	switch v := args[k].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
