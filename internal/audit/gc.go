package audit

import (
	"os"
	"path/filepath"
	"sort"
	"time"
)

// GC 同步清理会话与回收站（调用方自行放 goroutine）。
//   - sessions：按日期目录遍历，保留 retainDays 天 / maxSessions 场 /
//     maxMB 总量，任一条件触发即从最旧删起，直到全部满足；
//   - trash：home/trash 下修改时间超过 trashDays 天的条目删除。
//
// 某个维度参数 <=0 表示禁用该维度。单条目出错静默跳过，绝不中断整体清理。
func GC(home string, retainDays, maxSessions, maxMB, trashDays int) {
	gcSessions(filepath.Join(home, "sessions"), retainDays, maxSessions, maxMB)
	gcTrash(filepath.Join(home, "trash"), trashDays)
}

type sessionInfo struct {
	path string
	date time.Time
	size int64
}

func gcSessions(root string, retainDays, maxSessions, maxMB int) {
	dates, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var infos []sessionInfo
	for _, d := range dates {
		if !d.IsDir() {
			continue
		}
		day, err := time.ParseInLocation("2006-01-02", d.Name(), time.Local)
		if err != nil {
			continue // 非日期目录不动
		}
		dateDir := filepath.Join(root, d.Name())
		sessions, err := os.ReadDir(dateDir)
		if err != nil {
			continue
		}
		for _, s := range sessions {
			if !s.IsDir() {
				continue
			}
			p := filepath.Join(dateDir, s.Name())
			infos = append(infos, sessionInfo{path: p, date: day, size: dirSize(p)})
		}
	}
	// 最旧优先：先按日期，再按 id（ULID 本身按时间可排序）。
	sort.Slice(infos, func(i, j int) bool {
		if infos[i].date.Equal(infos[j].date) {
			return filepath.Base(infos[i].path) < filepath.Base(infos[j].path)
		}
		return infos[i].date.Before(infos[j].date)
	})

	var total int64
	for _, in := range infos {
		total += in.size
	}
	count := len(infos)
	maxBytes := int64(maxMB) * 1024 * 1024

	// 日期粒度截断：保留最近 retainDays 个完整天。
	var cutoff time.Time
	if retainDays > 0 {
		c := time.Now().AddDate(0, 0, -retainDays)
		cutoff = time.Date(c.Year(), c.Month(), c.Day(), 0, 0, 0, 0, time.Local)
	}

	for _, in := range infos {
		overAge := retainDays > 0 && in.date.Before(cutoff)
		overCount := maxSessions > 0 && count > maxSessions
		overSize := maxMB > 0 && total > maxBytes
		if !overAge && !overCount && !overSize {
			continue
		}
		if err := os.RemoveAll(in.path); err != nil {
			continue // 删不掉就跳过，不扣计数
		}
		count--
		total -= in.size
	}

	// 顺手清掉空的日期目录（仅当确实为空）。
	if dates2, err := os.ReadDir(root); err == nil {
		for _, d := range dates2 {
			if !d.IsDir() {
				continue
			}
			p := filepath.Join(root, d.Name())
			if entries, err := os.ReadDir(p); err == nil && len(entries) == 0 {
				_ = os.Remove(p)
			}
		}
	}
}

func gcTrash(root string, trashDays int) {
	if trashDays <= 0 {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -trashDays)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
}

// dirSize 统计目录内文件总字节数，出错按已统计部分返回。
func dirSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // 单条目出错跳过
		}
		if d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}
