package ui

import (
	"os"
	"time"

	"github.com/mattn/go-runewidth"
	"golang.org/x/term"
)

// spinner frames and frame interval (design.md 2.3: 80ms per frame).
var spinnerFrames = []rune{'⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏'}

const frameInterval = 80 * time.Millisecond

const defaultWidth = 80

// StartSpinner starts the one-line spinner goroutine. No-op in plain
// mode or when already running. Safe to call again after Stop.
func (u *UI) StartSpinner() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.plain || !u.tty || u.running {
		return
	}
	u.running = true
	u.frame = 0
	u.width = u.termWidthLocked()
	u.stopCh = make(chan struct{})
	u.doneCh = make(chan struct{})
	winch := make(chan os.Signal, 1)
	notifyWinch(winch)
	u.hideCursorLocked()
	u.drawLocked()
	go u.spinLoop(u.stopCh, u.doneCh, winch)
}

// SetStatus updates the status text (e.g. "删除 js 文件 · shell rm ·
// 第3步 · 2.1s"). Goroutine-safe; redraws immediately when visible.
func (u *UI) SetStatus(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status = s
	u.drawLocked()
}

// Stop clears the line, stops the goroutine and waits for the final
// frame cleanup to finish. Repeated calls (and calls before Start) are
// safe.
func (u *UI) Stop() {
	u.mu.Lock()
	if !u.running {
		u.mu.Unlock()
		return
	}
	u.running = false
	stop, done := u.stopCh, u.doneCh
	u.mu.Unlock()

	close(stop)
	<-done // spinLoop clears the line as its last act

	u.mu.Lock()
	u.clearLineLocked()
	u.showCursorLocked()
	u.mu.Unlock()
}

func (u *UI) spinLoop(stop <-chan struct{}, done chan<- struct{}, winch chan os.Signal) {
	defer close(done)
	defer unnotifyWinch(winch)
	ticker := time.NewTicker(frameInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			u.mu.Lock()
			u.clearLineLocked()
			u.mu.Unlock()
			return
		case <-winch:
			u.mu.Lock()
			u.width = u.termWidthLocked()
			u.drawLocked()
			u.mu.Unlock()
		case <-ticker.C:
			u.mu.Lock()
			u.frame = (u.frame + 1) % len(spinnerFrames)
			u.drawLocked()
			u.mu.Unlock()
		}
	}
}

// drawLocked repaints the status line: \x1b[2K\r + "⠹ <status>",
// truncated to the terminal width by display columns (CJK-aware).
func (u *UI) drawLocked() {
	if u.plain || !u.tty || !u.running {
		return
	}
	line := string(spinnerFrames[u.frame]) + " " + u.status
	w := u.width
	if w <= 0 {
		w = defaultWidth
	}
	line = runewidth.Truncate(line, w, "…")
	u.writeLocked("\x1b[2K\r" + line)
}

func (u *UI) termWidthLocked() int {
	if u.out != nil {
		if w, _, err := term.GetSize(int(u.out.Fd())); err == nil && w > 0 {
			return w
		}
	}
	return defaultWidth
}
