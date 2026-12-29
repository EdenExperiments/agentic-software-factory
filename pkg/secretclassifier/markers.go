package secretclassifier

import (
	"regexp"
	"strings"
)

type markerRule struct {
	re          *regexp.Regexp
	replacement string
}

var engineMarkerRules = []markerRule{
	{regexp.MustCompile(`(?i)<!--\s*(/?factory(?:[-_:][^>\r\n]*?)?)\s*-->`), "&lt;!-- [neutralized-marker:$1] --&gt;"},
	{regexp.MustCompile(`(?i)\bFactory-Test-Change\s*:`), "[neutralized-marker:Factory-Test-Change]"},
	{regexp.MustCompile(`(?i)\[\s*SCOPE-CONFLICT([^\]]*)\]`), "(neutralized-marker:SCOPE-CONFLICT$1)"},
	{regexp.MustCompile(`(?i)\breview-rating\s*:`), "[neutralized-marker:review-rating]"},
	{regexp.MustCompile(`(?i)(^|\n)([ \t]*#{1,6}[ \t]+)Durable[ \t]+Handoff\b`), "${1}${2}[neutralized-marker:Durable Handoff]"},
	{regexp.MustCompile(`(?i)<(/?untrusted_data\b[^>]*)>`), "&lt;$1&gt;"},
}

// NeutralizeEngineMarkers escapes forged internal engine, verdict, review,
// scope-conflict, handoff, and fence markers in untrusted agent stdout/stderr
// or user text before embedding in logs, comments, or PR bodies.
// Neutralization is deterministic and idempotent.
func NeutralizeEngineMarkers(input string) string {
	if !ContainsEngineMarker(input) {
		return input
	}
	out := input
	for _, rule := range engineMarkerRules {
		out = rule.re.ReplaceAllString(out, rule.replacement)
	}
	return out
}

// ContainsEngineMarker reports whether input contains any forged internal engine marker.
func ContainsEngineMarker(input string) bool {
	if strings.TrimSpace(input) == "" {
		return false
	}
	for _, rule := range engineMarkerRules {
		if rule.re.MatchString(input) {
			return true
		}
	}
	return false
}
