package health

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// maxMessageLen bounds any piece of platform text returned to a user.
const maxMessageLen = 200

const redacted = "[REDACTED]"

var secretPatterns = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?i)\b(authorization|proxy-authorization)\b\s*[:=]\s*(?:(?:bearer|basic)\s+)?\S+`), "${1}: " + redacted},
	{regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`), redacted},
	{regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|api[_-]?key|apikey|access[_-]?key)\b\s*[=:]\s*\S+`), "${1}=" + redacted},
	{regexp.MustCompile(`\bdt0[a-z]\d{2}\.[A-Za-z0-9]+\.[A-Za-z0-9]+`), redacted},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`), redacted},
	{regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`), redacted},
	{regexp.MustCompile(`[A-Za-z0-9+/_-]{32,}={0,2}`), redacted},
}

// clean masks what looks like a secret or an email address in text that came
// from the platform and cuts it to a bounded length. It is a safety net for
// log lines and exception text, not a guarantee.
func clean(s string) string {
	for _, p := range secretPatterns {
		s = p.re.ReplaceAllString(s, p.with)
	}
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxMessageLen {
		s = string([]rune(s)[:maxMessageLen]) + "..."
	}
	return s
}

var (
	digitsOrHex = regexp.MustCompile(`\b[0-9a-fA-F]{8,}\b|\d+`)
	spaces      = regexp.MustCompile(`\s+`)
)

// messageKey groups messages that differ only by numbers and identifiers.
func messageKey(s string) string {
	return spaces.ReplaceAllString(strings.ToLower(digitsOrHex.ReplaceAllString(s, "#")), " ")
}

// Redact masks what looks like a secret or an email address in text that came
// from a platform and bounds its length.
func Redact(s string) string { return clean(s) }

// MessageKey groups messages that differ only by numbers and identifiers.
func MessageKey(s string) string { return messageKey(s) }
