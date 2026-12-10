package agentspecs

import (
	"regexp"
	"strings"
)

var (
	untrustedCloseTagPattern = regexp.MustCompile(`(?i)<\s*/\s*untrusted_data`)
	untrustedOpenTagPattern  = regexp.MustCompile(`(?i)<\s*untrusted_data`)
)

// FenceUntrusted wraps untrusted GitHub issue, PR, or comment text inside explicit
// <untrusted_data source="...">...</untrusted_data> delimiters while neutralizing
// embedded tag sequences and escaping the source label to prevent fence breakout.
func FenceUntrusted(label, content string) string {
	safeLabel := sanitizeFenceLabel(label)
	safeBody := neutralizeUntrustedContent(content)
	if safeBody == "" {
		return "<untrusted_data source=\"" + safeLabel + "\">\n</untrusted_data>"
	}
	return "<untrusted_data source=\"" + safeLabel + "\">\n" + safeBody + "\n</untrusted_data>"
}

func sanitizeFenceLabel(raw string) string {
	cleaned := strings.ReplaceAll(raw, "\x00", "")
	cleaned = strings.ReplaceAll(cleaned, "\r", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\t", " ")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return "external"
	}
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"\"", "&quot;",
		"'", "&#39;",
		"<", "&lt;",
		">", "&gt;",
	)
	return replacer.Replace(cleaned)
}

func neutralizeUntrustedContent(raw string) string {
	s := strings.ReplaceAll(raw, "\x00", "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = untrustedCloseTagPattern.ReplaceAllString(s, "&lt;/untrusted_data")
	s = untrustedOpenTagPattern.ReplaceAllString(s, "&lt;untrusted_data")
	return strings.TrimRight(s, "\n")
}
