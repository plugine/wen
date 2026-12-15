package tools

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"wen/internal/core"
)

// readTool returns numbered text lines, or loads small images for the
// multimodal path. Binary files are refused with a hint.
type readTool struct{ r *Registry }

func (t *readTool) Name() string { return "read" }

func (t *readTool) Schema() core.FuncSchema {
	return core.FuncSchema{
		Name:        "read",
		Description: "读文件：文本带行号返回（供 edit 定位），图片走多模态。大文件用 offset/limit 分段读。",
		Parameters: objParams(map[string]any{
			"path":   strProp("文件路径"),
			"offset": intProp("起始行，1-based，默认1"),
			"limit":  intProp("行数，默认400"),
		}, "path"),
	}
}

const (
	maxImageBytes = 5 << 20 // 5MB
	bigTextBytes  = 1 << 20 // 1MB
)

func (t *readTool) Run(ctx context.Context, args map[string]any) core.ToolResult {
	start := time.Now()
	p := argString(args, "path")
	if p == "" {
		return stamp(start, failf("缺少 path 参数"))
	}
	abs := resolvePath(t.r.o.Cwd, p)
	st, err := os.Stat(abs)
	if err != nil {
		return stamp(start, fail("无法读取文件", err))
	}
	if st.IsDir() {
		return stamp(start, failf("%s 是目录，请用 ls 工具", abs))
	}

	f, err := os.Open(abs)
	if err != nil {
		return stamp(start, fail("打开文件失败", err))
	}
	defer f.Close()

	// 前 8KB 用于魔数与二进制检测。
	sample := make([]byte, 8192)
	n, err := io.ReadFull(f, sample)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return stamp(start, fail("读取文件失败", err))
	}
	sample = sample[:n]

	if mime, isImage := imageMagic(sample); isImage {
		return stamp(start, t.readImage(abs, mime, st.Size(), f))
	}
	if reason, binary := detectBinary(sample); binary {
		return stamp(start, failf("%s 疑似二进制文件（%s），拒绝读取；可用 shell 的 file/xxd 查看", abs, reason))
	}

	offset := argInt(args, "offset", 1)
	if offset < 1 {
		offset = 1
	}
	limit := argInt(args, "limit", 400)
	if limit <= 0 {
		limit = 400
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return stamp(start, fail("读取文件失败", err))
	}
	return stamp(start, t.readText(abs, f, st.Size(), offset, limit))
}

// readText streams the file in large chunks, keeps only
// [offset, offset+limit) and counts total lines. Only the selected range
// is materialized as strings, so huge files no longer allocate one
// string per line while counting.
func (t *readTool) readText(abs string, f *os.File, size int64, offset, limit int) core.ToolResult {
	br := bufio.NewReaderSize(f, 256<<10)
	var picked []string
	total := 0
	first, last := 0, 0
	var lineBuf []byte
	lineOpen := false
	finishLine := func() {
		if total >= offset && len(picked) < limit {
			content := strings.TrimRight(string(lineBuf), "\n")
			content = strings.TrimSuffix(content, "\r")
			picked = append(picked, fmt.Sprintf("%4d→%s", total, content))
			if first == 0 {
				first = total
			}
			last = total
		}
		lineBuf = lineBuf[:0]
		lineOpen = false
	}
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if !lineOpen {
				lineOpen = true
				total++
			}
			if total >= offset && len(picked) < limit {
				lineBuf = append(lineBuf, frag...)
			}
			if err == nil { // line ends at '\n'
				finishLine()
			}
		}
		if err != nil {
			if err == bufio.ErrBufferFull {
				continue
			}
			if err == io.EOF {
				if lineOpen {
					finishLine()
				}
				break
			}
			return fail("读取文件失败", err)
		}
		if len(frag) == 0 {
			// ReadSlice only returns an empty slice with an error; be
			// defensive against a reader that returns (0, nil).
			continue
		}
	}

	var header string
	if size > bigTextBytes {
		header = fmt.Sprintf("文件 %s（%s，共 %d 行，大文件仅返回指定范围，可用 offset/limit 翻页）\n",
			abs, humanSize(size), total)
	} else {
		header = fmt.Sprintf("文件 %s（共 %d 行）\n", abs, total)
	}
	body := strings.Join(picked, "\n")
	switch {
	case total == 0:
		body = "(空文件)"
	case len(picked) == 0:
		body = fmt.Sprintf("(offset=%d 超出总行数 %d，未返回内容)", offset, total)
	}
	data := header + body
	if len(picked) > 0 {
		data += fmt.Sprintf("\n(显示 %d–%d 行)", first, last)
	}

	text, truncated, blob := t.r.Truncate(data)
	meta := map[string]any{
		"total_lines": total,
		"offset":      offset,
		"limit":       limit,
		"truncated":   truncated,
	}
	if blob != "" {
		meta["blob"] = blob
	}
	return core.ToolResult{
		OK:      true,
		Summary: fmt.Sprintf("读取 %s：共 %d 行，返回 %d 行", abs, total, len(picked)),
		Data:    text,
		Meta:    meta,
	}
}

// readImage loads a ≤5MB image into ToolResult.Images.
func (t *readTool) readImage(abs, mime string, size int64, f *os.File) core.ToolResult {
	if size > maxImageBytes {
		return failf("图片 %s 超过 5MB 上限（%s），不加载", abs, humanSize(size))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail("读取图片失败", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxImageBytes+1))
	if err != nil {
		return fail("读取图片失败", err)
	}
	dims := "尺寸未知"
	if w, h, ok := imageDims(mime, data); ok {
		dims = fmt.Sprintf("%dx%d", w, h)
	}
	return core.ToolResult{
		OK:      true,
		Summary: "图片已加载: " + abs,
		Data:    fmt.Sprintf("图片 %s：%s，%s，%s", abs, dims, humanSize(size), mime),
		Meta:    map[string]any{"image": true, "mime": mime, "size": size},
		Images:  []core.Image{{MIME: mime, Data: data}},
	}
}

// imageMagic identifies png/jpg/webp/gif by leading bytes.
func imageMagic(b []byte) (mime string, ok bool) {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png", true
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return "image/jpeg", true
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif", true
	case len(b) >= 12 && bytes.HasPrefix(b, []byte("RIFF")) && string(b[8:12]) == "WEBP":
		return "image/webp", true
	}
	return "", false
}

// imageDims decodes dimensions; webp is parsed manually (no stdlib decoder).
func imageDims(mime string, data []byte) (w, h int, ok bool) {
	if mime != "image/webp" {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return 0, 0, false
		}
		return cfg.Width, cfg.Height, true
	}
	if len(data) < 30 {
		return 0, 0, false
	}
	le := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }
	switch string(data[12:16]) {
	case "VP8X": // extended: 24-bit canvas size minus one
		return le(data[24:27]) + 1, le(data[27:30]) + 1, true
	case "VP8 ": // lossy keyframe: start code 9d 01 2a then 14-bit dims
		if len(data) >= 30 && data[23] == 0x9d && data[24] == 0x01 && data[25] == 0x2a {
			return int(data[26]) | int(data[27]&0x3f)<<8, int(data[28]) | int(data[29]&0x3f)<<8, true
		}
	case "VP8L": // lossless: signature 0x2f then packed 14-bit dims
		if data[20] == 0x2f && len(data) >= 25 {
			bits := uint32(data[21]) | uint32(data[22])<<8 | uint32(data[23])<<16 | uint32(data[24])<<24
			return int(bits&0x3fff) + 1, int((bits>>14)&0x3fff) + 1, true
		}
	}
	return 0, 0, false
}

// detectBinary: NUL in the first 8KB, or a high ratio of invalid UTF-8.
func detectBinary(sample []byte) (reason string, binary bool) {
	if bytes.IndexByte(sample, 0) >= 0 {
		return "含 NUL 字节", true
	}
	if utf8.Valid(sample) {
		return "", false
	}
	invalid := 0
	for i := 0; i < len(sample); {
		r, size := utf8.DecodeRune(sample[i:])
		if r == utf8.RuneError && size == 1 {
			invalid++
		}
		i += size
	}
	// 采样尾部可能截断多字节字符，容忍少量无效；>10% 判为二进制。
	if len(sample) > 0 && invalid*10 > len(sample) {
		return fmt.Sprintf("非 UTF-8 字节占比 %d%%", invalid*100/len(sample)), true
	}
	return "", false
}
