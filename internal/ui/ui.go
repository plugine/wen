// Package ui implements wen's terminal UI: a one-line spinner,
// lightweight markdown rendering and terminal state protection
// (design-fast.md; v0.2 has no approval interaction).
//
// All terminal writes and spinner state are guarded by a single mutex,
// so SetStatus / Println / Restore are safe to call from different
// goroutines. v0.2 targets macOS/Linux only; the Windows branch points
// are kept (see winch_other.go) but not implemented.
package ui

import (
	"fmt"
	"os"
	"sync"

	"golang.org/x/term"
)

// UI owns the status line and every piece of terminal state wen touches.
// The zero value is not usable; construct with New.
type UI struct {
	out   *os.File
	tty   bool // out is a real terminal (re-checked in New)
	plain bool // no ANSI, no spinner: non-TTY / --json / TERM=dumb / NO_COLOR

	mu sync.Mutex

	// spinner state (all guarded by mu)
	running bool
	status  string
	frame   int
	width   int
	stopCh  chan struct{}
	doneCh  chan struct{}
}

// New builds a UI writing to out. plain should be set by the caller for
// --json / TERM=dumb / NO_COLOR; New additionally re-checks
// term.IsTerminal(out.Fd()) and forces plain mode when out is not a TTY.
func New(out *os.File, plain bool) *UI {
	tty := out != nil && term.IsTerminal(int(out.Fd()))
	return &UI{
		out:   out,
		tty:   tty,
		plain: plain || !tty,
	}
}

// IsTTY reports whether the interactive terminal UI is active
// (out is a terminal and plain mode was not requested).
func (u *UI) IsTTY() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.tty && !u.plain
}

// Println clears the status line, prints s as a full line, then redraws
// the spinner line if it is running. In plain mode it is a plain print.
func (u *UI) Println(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clearLineLocked()
	u.writeLocked(s + "\n")
	u.drawLocked()
}

// Gray wraps s in bright-black (gray). Plain mode returns s unchanged.
func (u *UI) Gray(s string) string {
	if u.plain {
		return s
	}
	return "\x1b[90m" + s + "\x1b[0m"
}

// Footer prints one gray line (elapsed / tools / tokens / cost / log id).
func (u *UI) Footer(s string) {
	u.Println(u.Gray(s))
}

// Restore brings the terminal back to a sane state from any path
// (panic recover, signal handler, normal exit): show the cursor, clear
// the line. It is mutex-guarded and safe to call repeatedly, including
// after Stop.
func (u *UI) Restore() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.tty && !u.plain {
		u.writeLocked("\x1b[?25h\x1b[2K\r")
	}
}

// --- internal helpers (mu must be held) ---

func (u *UI) writeLocked(s string) {
	if u.out == nil || s == "" {
		return
	}
	_, _ = fmt.Fprint(u.out, s)
}

func (u *UI) clearLineLocked() {
	if u.plain || !u.tty {
		return
	}
	u.writeLocked("\x1b[2K\r")
}

func (u *UI) showCursorLocked() {
	if u.plain || !u.tty {
		return
	}
	u.writeLocked("\x1b[?25h")
}

func (u *UI) hideCursorLocked() {
	if u.plain || !u.tty {
		return
	}
	u.writeLocked("\x1b[?25l")
}


