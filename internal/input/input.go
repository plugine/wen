// Package input normalizes argv / REPL / stdin into one task description.
package input

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"wen/internal/core"
)

type Flags struct {
	Yes        bool
	DryRun     bool
	Continue   bool
	JSON       bool
	Verbose    bool
	NoAudit    bool
	Help       bool
	Model      string
	MaxSteps   int
	Timeout    time.Duration
	Subcommand string
	SubArgs    []string
}

var reserved = map[string]bool{
	"init": true, "log": true, "sessions": true, "undo": true,
	"memo": true, "config": true, "doctor": true, "version": true, "audit": true,
}

var idRe = func(s string) bool {
	if len(s) < 4 || len(s) > 26 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZabcdefghjkmnpqrstvwxyz", c) {
			return false
		}
	}
	return true
}

// ParseArgs parses flags (only allowed before the first NL token), detects
// subcommands per the reserved-word rule, and returns the NL tokens.
func ParseArgs(argv []string) (Flags, []string, error) {
	var f Flags
	i := 0
	for ; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			i++
			return f, argv[i:], nil
		}
		if a == "-" {
			// stdin mode marker: task comes from stdin
			return f, argv[i:], nil
		}
		if !strings.HasPrefix(a, "-") || a == "" {
			break
		}
		name := a
		val := ""
		if j := strings.Index(a, "="); j >= 0 {
			name, val = a[:j], a[j+1:]
		}
		needVal := func() (string, error) {
			if val != "" {
				return val, nil
			}
			if i+1 < len(argv) {
				i++
				return argv[i], nil
			}
			return "", fmt.Errorf("flag %s 需要参数", name)
		}
		switch name {
		case "-y", "--yes":
			f.Yes = true
		case "-n", "--dry-run":
			f.DryRun = true
		case "-c", "--continue":
			f.Continue = true
		case "--json":
			f.JSON = true
		case "-v", "--verbose":
			f.Verbose = true
		case "--no-audit":
			f.NoAudit = true
		case "-h", "--help":
			f.Help = true
		case "-m", "--model":
			v, err := needVal()
			if err != nil {
				return f, nil, err
			}
			f.Model = v
		case "--max-steps":
			v, err := needVal()
			if err != nil {
				return f, nil, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 50 {
				return f, nil, fmt.Errorf("--max-steps 需要 1~50 的整数")
			}
			f.MaxSteps = n
		case "--timeout":
			v, err := needVal()
			if err != nil {
				return f, nil, err
			}
			if d, err := time.ParseDuration(v); err == nil {
				f.Timeout = d
			} else if n, err := strconv.Atoi(v); err == nil {
				f.Timeout = time.Duration(n) * time.Second
			} else {
				return f, nil, fmt.Errorf("--timeout 需要秒数或时长（如 60 或 90s）")
			}
		default:
			return f, nil, fmt.Errorf("未知 flag: %s（flag 只能出现在自然语言之前；wen --help 查看用法）", name)
		}
	}
	rest := argv[i:]
	if len(rest) == 0 {
		return f, nil, nil
	}
	// reserved word detection
	first := rest[0]
	if reserved[first] && !f.Help {
		if isSubcommand(first, rest[1:]) {
			f.Subcommand = first
			f.SubArgs = rest[1:]
			return f, nil, nil
		}
	}
	return f, rest, nil
}

func isSubcommand(word string, args []string) bool {
	switch word {
	case "init", "sessions", "doctor", "version":
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				return false
			}
		}
		return true
	case "log", "undo":
		for _, a := range args {
			if strings.HasPrefix(a, "-") || idRe(a) {
				continue
			}
			return false
		}
		return true
	case "config":
		return len(args) == 0 || (len(args) == 1 && args[0] == "edit")
	case "audit":
		return len(args) == 1 && args[0] == "purge"
	case "memo":
		if len(args) == 0 {
			return true
		}
		switch args[0] {
		case "ls", "search", "edit", "rm":
			return true
		}
		return false
	}
	return false
}

type Attachment struct {
	Path    string
	Content string
	Image   *core.Image
}

type Input struct {
	Task          string
	StdinEvidence string
	Attachments   []Attachment
	ShellHint     bool
}

// Build expands @files and merges stdin. stdinData is nil when stdin is a TTY.
func Build(cwd string, nlTokens []string, stdinData []byte) (Input, error) {
	var in Input
	// "-" marker: task entirely from stdin
	forceStdin := len(nlTokens) > 0 && nlTokens[0] == "-"
	if forceStdin {
		nlTokens = nlTokens[1:]
	}
	task := strings.Join(nlTokens, " ")

	// @file expansion
	existingPaths := 0
	for _, tok := range nlTokens {
		if strings.HasPrefix(tok, "@") && len(tok) > 1 {
			p := tok[1:]
			if !filepath.IsAbs(p) {
				p = filepath.Join(cwd, p)
			}
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				att, err := loadAttachment(p, st.Size())
				if err == nil {
					in.Attachments = append(in.Attachments, att)
				}
			}
		}
		// heuristic: many existing paths may mean glob expansion happened
		p := tok
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		if _, err := os.Stat(p); err == nil {
			existingPaths++
		}
	}
	in.ShellHint = existingPaths >= 4

	if stdinData != nil {
		if forceStdin || strings.TrimSpace(task) == "" {
			task = strings.TrimSpace(string(stdinData))
			if len(task) > 32*1024 {
				task = task[:32*1024] + "\n…[stdin 截断到 32KB]"
			}
		} else {
			ev := string(stdinData)
			if len(ev) > 32*1024 {
				ev = ev[:32*1024] + "\n…[stdin 截断到 32KB]"
			}
			in.StdinEvidence = ev
		}
	}
	in.Task = strings.TrimSpace(task)
	return in, nil
}

const (
	attachmentTextLimit = 8 * 1024
	attachmentImageMax  = 5 * 1024 * 1024
)

func loadAttachment(p string, size int64) (Attachment, error) {
	f, err := os.Open(p)
	if err != nil {
		return Attachment{}, err
	}
	defer f.Close()

	// 只读前 512 字节判定类型：文本附件不再把整个文件读进内存。
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return Attachment{}, err
	}
	if mime, ok := imageMime(head[:n]); ok {
		if size > attachmentImageMax {
			return Attachment{}, fmt.Errorf("图片超过 5MB")
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return Attachment{}, err
		}
		data, err := io.ReadAll(io.LimitReader(f, attachmentImageMax+1))
		if err != nil {
			return Attachment{}, err
		}
		if len(data) > attachmentImageMax {
			return Attachment{}, fmt.Errorf("图片超过 5MB")
		}
		return Attachment{Path: p, Image: &core.Image{MIME: mime, Data: data}}, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return Attachment{}, err
	}
	data, err := io.ReadAll(io.LimitReader(f, attachmentTextLimit))
	if err != nil {
		return Attachment{}, err
	}
	s := string(data)
	if size > attachmentTextLimit {
		s += "\n…[文件截断到 8KB]"
	}
	return Attachment{Path: p, Content: s}, nil
}

func imageMime(data []byte) (string, bool) {
	switch {
	case len(data) > 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png", true
	case len(data) > 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "image/jpeg", true
	case len(data) > 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp", true
	case len(data) > 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif", true
	}
	return "", false
}
