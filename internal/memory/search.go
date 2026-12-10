package memory

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Hit 是一次记忆检索命中：文件路径、1-based 行号、条目内容（不含命中后缀）。
type Hit struct {
	File string
	Line int
	Text string
}

// ---- 关键词提取 ----

// tokenRe：标识符/路径/技术词（含 . _ - /）或连续汉字串。
var tokenRe = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9._/\-]*|[\p{Han}]+`)

var enStop = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "but": true,
	"if": true, "then": true, "else": true, "of": true, "to": true, "in": true,
	"on": true, "at": true, "by": true, "for": true, "with": true, "from": true,
	"as": true, "is": true, "are": true, "was": true, "were": true, "be": true,
	"been": true, "being": true, "am": true, "do": true, "does": true, "did": true,
	"done": true, "have": true, "has": true, "had": true, "will": true, "would": true,
	"can": true, "could": true, "should": true, "shall": true, "may": true,
	"might": true, "must": true, "it": true, "its": true, "this": true, "that": true,
	"these": true, "those": true, "i": true, "me": true, "my": true, "we": true,
	"our": true, "you": true, "your": true, "he": true, "she": true, "they": true,
	"them": true, "his": true, "her": true, "their": true, "what": true, "which": true,
	"who": true, "whom": true, "how": true, "when": true, "where": true, "why": true,
	"all": true, "any": true, "both": true, "each": true, "few": true, "more": true,
	"most": true, "other": true, "some": true, "such": true, "no": true, "nor": true,
	"not": true, "only": true, "own": true, "same": true, "so": true, "than": true,
	"too": true, "very": true, "just": true, "please": true, "help": true,
	"want": true, "need": true, "make": true, "use": true, "using": true,
}

// 中文整词停用词（常见代词/疑问/连接/泛化动词）。
var zhStop = map[string]bool{
	"我们": true, "你们": true, "他们": true, "这个": true, "那个": true,
	"这些": true, "那些": true, "什么": true, "怎么": true, "如何": true,
	"为什么": true, "可以": true, "需要": true, "应该": true, "一下": true,
	"现在": true, "然后": true, "但是": true, "因为": true, "所以": true,
	"如果": true, "就是": true, "还是": true, "或者": true, "以及": true,
	"对于": true, "关于": true, "通过": true, "使用": true, "进行": true,
	"实现": true, "帮我": true, "请帮": true, "一个": true, "没有": true,
}

// 中文虚词/停用字：包含这些字的二元切分词一律丢弃。
var zhStopChars = map[rune]bool{
	'的': true, '了': true, '吗': true, '呢': true, '吧': true, '啊': true,
	'呀': true, '嘛': true, '哦': true, '哈': true, '是': true, '我': true,
	'你': true, '他': true, '她': true, '它': true, '请': true, '帮': true,
	'把': true, '被': true, '让': true, '给': true, '和': true, '与': true,
	'或': true, '及': true, '在': true, '就': true, '都': true, '也': true,
	'还': true, '又': true, '要': true, '会': true, '能': true, '有': true,
	'无': true, '不': true, '没': true, '很': true, '太': true, '更': true,
	'最': true, '再': true, '才': true, '只': true, '这': true, '那': true,
	'哪': true, '谁': true, '怎': true, '为': true, '因': true, '所': true,
	'以': true, '于': true, '对': true, '从': true, '到': true, '向': true,
	'往': true, '用': true, '做': true, '干': true, '弄': true, '搞': true,
}

// Keywords 从任务文本提取 ≤6 个关键词：去中英文停用词，保留标识符/路径/
// 技术词（含 . _ - / 的 token）、英文词、≥2 字中文词（简单二元切分）。
// 优先级：标识符/路径 > 英文词 > 中文整词（≤4 字）> 中文二元切分；去重。
func Keywords(task string) []string {
	var tech, en, zhWhole, zhGrams []string
	for _, tok := range tokenRe.FindAllString(task, -1) {
		switch {
		case strings.ContainsAny(tok, "._-/"):
			// 标识符/路径：去掉首尾残留的连接符。
			tok = strings.Trim(tok, ".-/")
			if len(tok) >= 2 {
				tech = append(tech, tok)
			}
		case isASCIIWord(tok):
			w := strings.ToLower(tok)
			if len(w) >= 2 && !enStop[w] {
				en = append(en, w)
			}
		default: // 汉字串
			r := []rune(tok)
			if len(r) >= 2 && len(r) <= 4 && !zhStop[tok] && !hasStopChar(r) {
				zhWhole = append(zhWhole, tok)
			}
			// 简单切分：不重叠二元组。
			for i := 0; i+2 <= len(r); i += 2 {
				g := r[i : i+2]
				w := string(g)
				if !zhStop[w] && !hasStopChar(g) {
					zhGrams = append(zhGrams, w)
				}
			}
		}
	}
	seen := make(map[string]bool)
	var out []string
	for _, group := range [][]string{tech, en, zhWhole, zhGrams} {
		for _, w := range group {
			k := strings.ToLower(w)
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, w)
			if len(out) >= 6 {
				return out
			}
		}
	}
	return out
}

func isASCIIWord(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func hasStopChar(rs []rune) bool {
	for _, r := range rs {
		if zhStopChars[r] {
			return true
		}
	}
	return false
}

// ---- 检索 ----

// Search 对 global.md 与 <project-slug>.md 逐行做不区分大小写的包含匹配，
// 按命中关键词数降序取 top（同分按条目时间新→旧）。文件不存在返回空。
// top<=0 时默认 5。匹配对象是条目内容（忽略时间戳与命中后缀）。
func Search(home, project string, keywords []string, top int) []Hit {
	if top <= 0 {
		top = 5
	}
	if len(keywords) == 0 {
		return nil
	}
	kws := make([]string, 0, len(keywords))
	seen := make(map[string]bool)
	for _, k := range keywords {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != "" && !seen[k] {
			seen[k] = true
			kws = append(kws, k)
		}
	}

	type scored struct {
		hit   Hit
		score int
		ts    time.Time
	}
	var candidates []scored
	for _, file := range Files(home, project) {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for i, ln := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(ln) == "" {
				continue
			}
			text, ts := ln, time.Time{}
			if e, ok := parseEntry(ln); ok {
				text, ts = e.content, e.ts
			}
			lower := strings.ToLower(text)
			score := 0
			for _, k := range kws {
				if strings.Contains(lower, k) {
					score++
				}
			}
			if score > 0 {
				candidates = append(candidates, scored{Hit{File: file, Line: i + 1, Text: text}, score, ts})
			}
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].ts.After(candidates[j].ts)
	})
	if len(candidates) > top {
		candidates = candidates[:top]
	}
	hits := make([]Hit, 0, len(candidates))
	for _, c := range candidates {
		hits = append(hits, c.hit)
	}
	return hits
}
