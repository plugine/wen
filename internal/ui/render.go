package ui

import (
	"regexp"
	"strings"

	"github.com/mattn/go-runewidth"
)

// Lightweight markdown → ANSI (design.md 2.5): **bold**, `code`,
// - / * lists keep their marker, # headings become bold, simple
// pipe tables are column-aligned by display width (CJK-aware).
// No heavy rendering library. Plain mode returns md unchanged.

var (
	reBold    = regexp.MustCompile(`\*\*(.+?)\*\*`)
	reCode    = regexp.MustCompile("`([^`]+)`")
	reHead    = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	reSepCell = regexp.MustCompile(`^:?-+:?$`)
)

const (
	ansiBold  = "\x1b[1m"
	ansiCyan  = "\x1b[36m"
	ansiReset = "\x1b[0m"
)

// RenderFinal renders the model's final markdown answer to ANSI.
// It returns the string; the caller prints it (via Println or stdout).
func (u *UI) RenderFinal(md string) string {
	if u.plain {
		return md
	}
	lines := strings.Split(md, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	for i := 0; i < len(lines); i++ {
		ln := lines[i]
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			out = append(out, u.Gray(ln))
			continue
		}
		if inFence {
			out = append(out, ansiCyan+ln+ansiReset)
			continue
		}
		// Table block: consecutive lines starting with '|'.
		if strings.HasPrefix(trimmed, "|") {
			j := i
			for j < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[j]), "|") {
				j++
			}
			if j-i >= 2 {
				out = append(out, u.renderTable(lines[i:j])...)
				i = j - 1
				continue
			}
		}
		out = append(out, u.renderLine(ln))
	}
	return strings.Join(out, "\n")
}

// renderLine handles headings, list markers and inline styling.
func (u *UI) renderLine(ln string) string {
	if m := reHead.FindStringSubmatch(ln); m != nil {
		body := u.inline(m[2])
		// Keep bold alive across inner resets (e.g. inline code).
		body = strings.ReplaceAll(body, ansiReset, ansiReset+ansiBold)
		return ansiBold + body + ansiReset
	}
	// Lists: keep the - / * marker, style the rest.
	indent := ln[:len(ln)-len(strings.TrimLeft(ln, " \t"))]
	rest := strings.TrimLeft(ln, " \t")
	if strings.HasPrefix(rest, "- ") || strings.HasPrefix(rest, "* ") {
		return indent + rest[:2] + u.inline(rest[2:])
	}
	return u.inline(ln)
}

// inline applies `code` → cyan and **bold** → bold.
func (u *UI) inline(s string) string {
	s = reCode.ReplaceAllString(s, ansiCyan+"$1"+ansiReset)
	s = reBold.ReplaceAllString(s, ansiBold+"$1"+ansiReset)
	return s
}

// renderTable aligns a simple pipe table by display columns. Cells keep
// their text; separator rows are regenerated to the column widths.
func (u *UI) renderTable(lines []string) []string {
	rows := make([][]string, len(lines))
	sep := make([]bool, len(lines))
	cols := 0
	for i, ln := range lines {
		cells := splitTableRow(ln)
		rows[i] = cells
		if len(cells) > cols {
			cols = len(cells)
		}
		sep[i] = len(cells) > 0
		for _, c := range cells {
			if !reSepCell.MatchString(c) {
				sep[i] = false
				break
			}
		}
	}
	widths := make([]int, cols)
	for i, cells := range rows {
		if sep[i] {
			continue
		}
		for j, c := range cells {
			if w := runewidth.StringWidth(c); w > widths[j] {
				widths[j] = w
			}
		}
	}
	out := make([]string, len(lines))
	for i, cells := range rows {
		var b strings.Builder
		b.WriteString("|")
		for j := 0; j < cols; j++ {
			if sep[i] {
				b.WriteString(strings.Repeat("-", widths[j]+2))
				b.WriteString("|")
				continue
			}
			cell := ""
			if j < len(cells) {
				cell = cells[j]
			}
			pad := widths[j] - runewidth.StringWidth(cell)
			if pad < 0 {
				pad = 0
			}
			b.WriteString(" " + u.inline(cell) + strings.Repeat(" ", pad) + " |")
		}
		out[i] = b.String()
	}
	return out
}

// splitTableRow trims the outer pipes and splits into trimmed cells.
func splitTableRow(ln string) []string {
	s := strings.TrimSpace(ln)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	parts := strings.Split(s, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}
