//go:build darwin || linux

package ui

import (
	"os"
	"os/signal"
	"syscall"
)

// notifyWinch subscribes ch to SIGWINCH so the spinner can re-measure
// the terminal width (macOS/Linux; design.md 4.7).
func notifyWinch(ch chan<- os.Signal) { signal.Notify(ch, syscall.SIGWINCH) }

func unnotifyWinch(ch chan<- os.Signal) { signal.Stop(ch) }
