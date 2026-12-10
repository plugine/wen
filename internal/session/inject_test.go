package session

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// TestInjection 表驱动验证分级注入：层级内容、字节预算、其它项目标注、截断。
func TestInjection(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	mk := func(id, project, goal string, ageHours int, status string) IndexEntry {
		return IndexEntry{
			ID: id, TS: now.Add(-time.Duration(ageHours) * time.Hour),
			Project: project, Goal: goal, Result: "完成 " + goal, Status: status,
		}
	}
	longGoal := strings.Repeat("很长的目标", 40) // 240 字节 × 5 = 1200 字节

	cases := []struct {
		name            string
		entries         []IndexEntry
		wantEmpty       bool
		wantContains    []string
		wantNotContains []string
	}{
		{
			name:      "无条目返回空",
			entries:   nil,
			wantEmpty: true,
		},
		{
			name: "第1场含完整动作清单与逆操作",
			entries: []IndexEntry{{
				ID: "01JABCDEFGHJKMNPQRSTVWXYZ0", TS: now.Add(-3 * time.Hour),
				Project: "/p/a", Goal: "挪走 storage", Result: "已挪走", Status: "success",
				Actions: []Action{{Tool: "shell", Intent: "移动目录", Command: "mv storage ../backup/storage", Paths: []string{"/p/a/storage"}, Result: "ok", OK: true}},
				Undo:    []UndoOp{{Kind: "reverse_move", Desc: "把 ../backup/storage 挪回 storage"}},
			}},
			wantContains: []string{"上一场", "3h前", "挪走 storage", "mv storage ../backup/storage", "把 ../backup/storage 挪回 storage", "wen undo 01JABCDE", "成功"},
		},
		{
			name: "第4场起为单行且含成功失败",
			entries: []IndexEntry{
				mk("01J0000000000000000000000A", "/p/a", "任务一", 1, "success"),
				mk("01J0000000000000000000000B", "/p/a", "任务二", 2, "success"),
				mk("01J0000000000000000000000C", "/p/a", "任务三", 3, "failed"),
				mk("01J0000000000000000000000D", "/p/a", "任务四", 4, "success"),
				mk("01J0000000000000000000000E", "/p/a", "任务五", 30, "failed"),
			},
			wantContains:    []string{"[4h前] 任务四 → 完成 任务四(成功)", "[1d前] 任务五 → 完成 任务五(失败)"},
			wantNotContains: []string{"动作清单"},
		},
		{
			name: "非当前项目标注其它项目",
			entries: []IndexEntry{
				mk("01J0000000000000000000000A", "/p/other", "别的项目", 1, "success"),
				mk("01J0000000000000000000000B", "/p/a", "本项目一", 2, "success"),
				mk("01J0000000000000000000000C", "/p/a", "本项目二", 3, "success"),
			},
			wantContains: []string{"[其它项目]"},
		},
		{
			name: "超长目标按字节截断",
			entries: []IndexEntry{
				mk("01J0000000000000000000000A", "/p/a", "短目标", 1, "success"),
				mk("01J0000000000000000000000B", "/p/a", longGoal, 2, "success"),
				mk("01J0000000000000000000000C", "/p/a", longGoal, 3, "success"),
				mk("01J0000000000000000000000D", "/p/a", longGoal, 4, "success"),
			},
			wantContains: []string{"…"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Injection(tc.entries, now)
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("want empty, got %q", got)
				}
				return
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in:\n%s", want, got)
				}
			}
			for _, not := range tc.wantNotContains {
				if strings.Contains(got, not) {
					t.Errorf("unexpected %q in:\n%s", not, got)
				}
			}
			// 逐块字节预算与 UTF-8 完整性。
			blocks := strings.Split(got, "\n\n")
			for i, b := range blocks {
				max := tier3MaxBytes
				switch {
				case i == 0:
					max = tier1MaxBytes
				case i <= 2:
					max = tier2MaxBytes
				}
				if len(b) > max {
					t.Errorf("block %d: %d bytes > budget %d", i, len(b), max)
				}
				if !utf8.ValidString(b) {
					t.Errorf("block %d: invalid UTF-8 after truncation", i)
				}
				if i >= 3 && strings.Contains(b, "\n") {
					t.Errorf("block %d: tier3 must be single line", i)
				}
			}
		})
	}
}
