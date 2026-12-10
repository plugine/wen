//go:build !darwin && !linux

package ui

import "os"

// Windows branch point (design.md 4.7): v0.1 only guarantees
// macOS/Linux; Windows goes through WSL. On other platforms there is
// no SIGWINCH — width is measured once at StartSpinner and kept.
func notifyWinch(ch chan<- os.Signal)   {}
func unnotifyWinch(ch chan<- os.Signal) {}
