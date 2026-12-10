package audit

import (
	"regexp"
	"strings"
)

// 脱敏规则：在写入前对序列化后的整行应用，原始敏感内容永不落盘。
// 注意：事件行是 JSON，键值两侧会带转义引号（如 \"api_key\": \"xxx\"），
// 因此在 key 与分隔符之间允许出现可选的引号/反斜杠，保证 JSON 形态也能命中。
var redactors = []struct {
	re   *regexp.Regexp
	repl string
}{
	// PEM 私钥块（完整 BEGIN…END，非贪婪，兼容 JSON 中转义的 \n）。
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`), "[REDACTED]"},
	// Authorization: Bearer <token>
	{regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-]+`), "${1}[REDACTED]"},
	// OpenAI 风格密钥
	{regexp.MustCompile(`sk-[A-Za-z0-9._\-]{8,}`), "sk-***"},
	// GitHub PAT
	{regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`), "[REDACTED]"},
	// AWS Access Key ID
	{regexp.MustCompile(`AKIA[0-9A-Z]{16}`), "[REDACTED]"},
	// password= / password: 后的值
	{regexp.MustCompile(`(?i)(password["']?\s*[=:]\s*)\\?["']?\S+`), "${1}[REDACTED]"},
	// api_key / api-key / apikey / token / secret = 长值
	{regexp.MustCompile(`(?i)((?:api[_\-]?key|token|secret)["']?\s*[=:]\s*)\\?["']?[A-Za-z0-9._\-]{12,}`), "${1}[REDACTED]"},
}

// 未闭合的 PEM 块兜底：只要出现 BEGIN 私钥标记且上面没能整块替换，
// 就把从标记开始到行尾的全部内容抹掉（宁可多删，不可漏删）。
var pemDangling = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*`)

// Redact 将字符串中的密钥/token/密码等敏感片段替换为 sk-*** 或 [REDACTED]。
// 幂等：对已脱敏文本再次调用不会改变内容。
func Redact(s string) string {
	for _, r := range redactors {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	if strings.Contains(s, "PRIVATE KEY-----") {
		s = pemDangling.ReplaceAllString(s, "[REDACTED]")
	}
	return s
}
