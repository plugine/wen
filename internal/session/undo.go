package session

import (
	"fmt"

	"wen/internal/core"
)

// BuildUndo 由变更清单规则化生成逆操作（design 4.8，不靠模型）：
//   - move → reverse_move（反向挪回）
//   - delete → restore_trash（从回收站还原）
//   - overwrite/append/edit → restore_blob（用备份还原原内容）
//   - create → delete_created（删除新建文件）
//
// 未知 kind 跳过；每个 Change 至多生成一条 UndoOp。
func BuildUndo(changes []core.Change) []UndoOp {
	var ops []UndoOp
	for _, c := range changes {
		switch c.Kind {
		case "move":
			ops = append(ops, UndoOp{
				Kind: "reverse_move",
				From: c.Path, // move 的 Path 是目的地（当前位置）
				To:   c.From, // 挪回原位置
				Desc: fmt.Sprintf("把 %s 挪回 %s", c.Path, c.From),
			})
		case "delete":
			ops = append(ops, UndoOp{
				Kind:      "restore_trash",
				TrashPath: c.TrashPath,
				To:        c.Path,
				Desc:      fmt.Sprintf("从回收站 %s 还原 %s", c.TrashPath, c.Path),
			})
		case "overwrite", "append", "edit":
			ops = append(ops, UndoOp{
				Kind:     "restore_blob",
				BlobPath: c.BlobPath,
				To:       c.Path,
				Desc:     fmt.Sprintf("用备份 %s 还原 %s 的原内容", c.BlobPath, c.Path),
			})
		case "create":
			ops = append(ops, UndoOp{
				Kind: "delete_created",
				Path: c.Path,
				Desc: fmt.Sprintf("删除新建的 %s", c.Path),
			})
		}
	}
	return ops
}
