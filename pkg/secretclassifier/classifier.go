// Package secretclassifier provides pure, zero-I/O secret classification and
// sliding-window redaction for logs, diffs, streams, and source files.
package secretclassifier

import (
	"bytes"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Finding describes a single detected secret span in scanned input.
// Raw secret values are intentionally omitted to prevent accidental logging.
type Finding struct {
	Rule  string
	Start int
	End   int
	Line  int
}

type registeredLiteral struct {
	name    string
	literal string
}

type ruleSpec struct {
	name     string
	re       *regexp.Regexp
	group    int // 0 = full match, 1 = first capture group
	validate func(fullMatch, secret string) bool
}

// Classifier detects and redacts credentials, tokens, private keys, and
// registered per-run ephemeral literals while allowlisting lockfile and git
// metadata hashes.
type Classifier struct {
	mu       sync.RWMutex
	rules    []ruleSpec
	literals []registeredLiteral
}

var (
	allowGitSHA40  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	allowSHA256Hex = regexp.MustCompile(`^(?:@?sha256:)[0-9a-f]{64}$`)
	allowGoSumHash = regexp.MustCompile(`^h1:[A-Za-z0-9+/]{43}=$`)
	allowSRIHash   = regexp.MustCompile(`^sha(?:1|256|384|512)-[A-Za-z0-9+/]{20,}={0,2}$`)
	allowGitHeader = regexp.MustCompile(`^(?:commit [0-9a-f]{40}|tree [0-9a-f]{40}|parent [0-9a-f]{40}|index [0-9a-f]+\.\.[0-9a-f]+(?: \d+)?|diff --git |--- [ab]/|\+\+\+ [ab]/|@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@)`)
)

// New returns a Classifier configured with all built-in secret detection rules.
func New() *Classifier {
	return &Classifier{
		rules: buildDefaultRules(),
	}
}

func buildDefaultRules() []ruleSpec {
	return []ruleSpec{
		{
			name: "private_key_pem",
			re:   regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----[\s\S]*?-----END (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`),
		},
		{
			name: "github_fine_grained_pat",
			re:   regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,255}\b`),
		},
		{
			name: "github_pat",
			re:   regexp.MustCompile(`\bghp_[A-Za-z0-9]{36,}\b`),
		},
		{
			name: "github_oauth",
			re:   regexp.MustCompile(`\bgho_[A-Za-z0-9]{36,}\b`),
		},
		{
			name: "github_app_token",
			re:   regexp.MustCompile(`\b(?:ghu|ghs|ghr)_[A-Za-z0-9]{36,}\b`),
		},
		{
			name: "anthropic_api_key",
			re:   regexp.MustCompile(`\bsk-ant-(?:api\d{2}-)?[A-Za-z0-9_-]{20,}\b`),
		},
		{
			name: "openai_api_key",
			re:   regexp.MustCompile(`\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{20,}\b`),
			validate: func(_, secret string) bool {
				return !strings.HasPrefix(secret, "sk-ant-")
			},
		},
		{
			name: "google_api_key",
			re:   regexp.MustCompile(`\bAIza[0-9A-Za-z\-_]{35}\b`),
		},
		{
			name: "aws_access_key_id",
			re:   regexp.MustCompile(`\b(?:AKIA|ASIA|AROA|AIDA|ANPA|ANVA|APKA)[0-9A-Z]{16}\b`),
		},
		{
			name:  "aws_secret_access_key",
			re:    regexp.MustCompile(`(?i)\b(?:aws_secret_access_key|aws_secret_key|secret_access_key)\b\s*[:=]\s*["']?([A-Za-z0-9/+=]{40})["']?`),
			group: 1,
			validate: func(_, secret string) bool {
				return !isPlaceholder(secret) && !isAllowlistedHash(secret)
			},
		},
		{
			name: "jwt",
			re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\b`),
		},
		{
			name:  "postgres_dsn_password",
			re:    regexp.MustCompile(`postgres(?:ql)?://[^:\s/@]+:([^@\s/]+)@[^\s/]+`),
			group: 1,
			validate: func(_, secret string) bool {
				return !isPlaceholder(secret)
			},
		},
		{
			name:  "generic_bearer_token",
			re:    regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9\-._~+/]{16,}=*)`),
			group: 1,
			validate: func(_, secret string) bool {
				return !isPlaceholder(secret) && !isAllowlistedHash(secret)
			},
		},
		{
			name:  "high_entropy_secret",
			re:    regexp.MustCompile(`(?i)\b(?:api[_-]?key|api[_-]?secret|auth[_-]?token|access[_-]?token|refresh[_-]?token|secret[_-]?key|private[_-]?key|client[_-]?secret|webhook[_-]?secret|signing[_-]?secret|password|passwd|secret|token|credential)\b\s*[:=]\s*["']?([A-Za-z0-9\-._~+/=]{16,256})["']?`),
			group: 1,
			validate: func(_, secret string) bool {
				return isHighEntropySecret(secret)
			},
		},
	}
}

// RegisterLiteral registers an exact-match per-run ephemeral token or password
// to be redacted as [REDACTED:registered_literal].
func (c *Classifier) RegisterLiteral(name, literal string) {
	if literal == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.literals {
		if c.literals[i].literal == literal {
			c.literals[i].name = name
			return
		}
	}
	c.literals = append(c.literals, registeredLiteral{
		name:    name,
		literal: literal,
	})
}

// MaxLiteralLen returns the byte length of the longest registered literal,
// or 0 if none are registered.
func (c *Classifier) MaxLiteralLen() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	maxLen := 0
	for _, lit := range c.literals {
		if len(lit.literal) > maxLen {
			maxLen = len(lit.literal)
		}
	}
	return maxLen
}

type spanFinding struct {
	Finding
	matchStart int
}

// Scan inspects input and returns all non-overlapping secret findings ordered
// by byte offset.
func (c *Classifier) Scan(input string) []Finding {
	spans := c.scanSpans(input)
	if len(spans) == 0 {
		return nil
	}
	out := make([]Finding, len(spans))
	for i := range spans {
		out[i] = spans[i].Finding
	}
	assignLines(input, out)
	return out
}

func (c *Classifier) scanSpans(input string) []spanFinding {
	if input == "" {
		return nil
	}
	raw := c.collectRawSpans(input)
	if len(raw) == 0 {
		return nil
	}
	return resolveSpanOverlaps(raw)
}

// ScanFile inspects file content with awareness of lockfile and metadata paths.
func (c *Classifier) ScanFile(path string, content []byte) []Finding {
	if len(content) == 0 {
		return nil
	}
	// Hash allowlists already filter lockfile integrity hashes regardless of path,
	// while still catching real tokens embedded in lockfile URLs or comments.
	_ = path
	return c.Scan(string(content))
}

// ScanDiff inspects unified diff text, scanning added/context lines and commit
// messages while skipping git diff metadata headers.
func (c *Classifier) ScanDiff(diffText string) []Finding {
	if diffText == "" {
		return nil
	}
	var findings []Finding
	offset := 0
	lineNum := 1
	for offset < len(diffText) {
		end := strings.IndexByte(diffText[offset:], '\n')
		var line string
		if end == -1 {
			line = diffText[offset:]
		} else {
			line = diffText[offset : offset+end]
		}
		findings = append(findings, c.scanDiffLine(line, offset, lineNum)...)
		if end == -1 {
			break
		}
		offset += end + 1
		lineNum++
	}
	return findings
}

func (c *Classifier) scanDiffLine(line string, lineOffset, lineNum int) []Finding {
	if allowGitHeader.MatchString(line) || strings.HasPrefix(line, "-") {
		return nil
	}
	prefixLen := 0
	trimmed := line
	if strings.HasPrefix(line, "+") {
		prefixLen = 1
		trimmed = line[1:]
	}
	found := c.Scan(trimmed)
	for i := range found {
		found[i].Start += lineOffset + prefixLen
		found[i].End += lineOffset + prefixLen
		found[i].Line = lineNum
	}
	return found
}

// Redact replaces all detected secrets in input with [REDACTED:<rule>].
func (c *Classifier) Redact(input string) string {
	findings := c.Scan(input)
	if len(findings) == 0 {
		return input
	}
	var b strings.Builder
	b.Grow(len(input))
	cursor := 0
	for _, f := range findings {
		if f.Start < cursor {
			continue
		}
		b.WriteString(input[cursor:f.Start])
		b.WriteString("[REDACTED:")
		b.WriteString(f.Rule)
		b.WriteByte(']')
		cursor = f.End
	}
	b.WriteString(input[cursor:])
	return b.String()
}

// RedactBytes replaces all detected secrets in input with [REDACTED:<rule>].
func (c *Classifier) RedactBytes(input []byte) []byte {
	if len(input) == 0 {
		return input
	}
	findings := c.Scan(string(input))
	if len(findings) == 0 {
		out := make([]byte, len(input))
		copy(out, input)
		return out
	}
	var b bytes.Buffer
	b.Grow(len(input))
	cursor := 0
	for _, f := range findings {
		if f.Start < cursor {
			continue
		}
		b.Write(input[cursor:f.Start])
		b.WriteString("[REDACTED:")
		b.WriteString(f.Rule)
		b.WriteByte(']')
		cursor = f.End
	}
	b.Write(input[cursor:])
	return b.Bytes()
}

func (c *Classifier) collectRawSpans(input string) []spanFinding {
	var raw []spanFinding
	c.mu.RLock()
	literals := make([]registeredLiteral, len(c.literals))
	copy(literals, c.literals)
	c.mu.RUnlock()

	for _, lit := range literals {
		raw = appendLiteralMatches(raw, input, lit.literal)
	}
	for _, rule := range c.rules {
		raw = appendRuleMatches(raw, input, rule)
	}
	return raw
}

func appendLiteralMatches(dst []spanFinding, input, literal string) []spanFinding {
	idx := 0
	for idx <= len(input)-len(literal) {
		pos := strings.Index(input[idx:], literal)
		if pos == -1 {
			break
		}
		start := idx + pos
		end := start + len(literal)
		dst = append(dst, spanFinding{
			Finding: Finding{
				Rule:  "registered_literal",
				Start: start,
				End:   end,
			},
			matchStart: start,
		})
		idx = end
	}
	return dst
}

func appendRuleMatches(dst []spanFinding, input string, rule ruleSpec) []spanFinding {
	matches := rule.re.FindAllStringSubmatchIndex(input, -1)
	for _, m := range matches {
		start, end := matchSpan(m, rule.group)
		if start < 0 || end <= start {
			continue
		}
		full := input[m[0]:m[1]]
		secret := input[start:end]
		if isAllowlistedContext(input, start, end, secret) {
			continue
		}
		if rule.validate != nil && !rule.validate(full, secret) {
			continue
		}
		dst = append(dst, spanFinding{
			Finding: Finding{
				Rule:  rule.name,
				Start: start,
				End:   end,
			},
			matchStart: m[0],
		})
	}
	return dst
}

func matchSpan(m []int, group int) (int, int) {
	idx := group * 2
	if idx+1 >= len(m) {
		return -1, -1
	}
	return m[idx], m[idx+1]
}

func resolveSpanOverlaps(raw []spanFinding) []spanFinding {
	sort.SliceStable(raw, func(i, j int) bool {
		if raw[i].Start != raw[j].Start {
			return raw[i].Start < raw[j].Start
		}
		return (raw[i].End - raw[i].Start) > (raw[j].End - raw[j].Start)
	})
	var out []spanFinding
	lastEnd := 0
	for _, f := range raw {
		if f.Start < lastEnd {
			continue
		}
		out = append(out, f)
		lastEnd = f.End
	}
	return out
}

func assignLines(input string, findings []Finding) {
	line := 1
	pos := 0
	for i := range findings {
		if findings[i].Start > pos {
			line += strings.Count(input[pos:findings[i].Start], "\n")
			pos = findings[i].Start
		}
		findings[i].Line = line
	}
}

func isAllowlistedContext(input string, start, end int, secret string) bool {
	if isAllowlistedHash(secret) {
		return true
	}
	// Check surrounding token on the same line for @sha256:... or h1:...=
	lineStart := strings.LastIndexByte(input[:start], '\n') + 1
	lineEnd := len(input)
	if nl := strings.IndexByte(input[end:], '\n'); nl >= 0 {
		lineEnd = end + nl
	}
	line := input[lineStart:lineEnd]
	if allowGitHeader.MatchString(line) {
		return true
	}
	if strings.Contains(line, "@sha256:") && allowGitSHA40.MatchString(secret) {
		return true
	}
	return false
}

func isAllowlistedHash(s string) bool {
	if allowGitSHA40.MatchString(s) {
		return true
	}
	if allowSHA256Hex.MatchString(s) {
		return true
	}
	if allowGoSumHash.MatchString(s) {
		return true
	}
	if allowSRIHash.MatchString(s) {
		return true
	}
	return false
}

func isHighEntropySecret(s string) bool {
	if len(s) < 16 || len(s) > 256 {
		return false
	}
	if isAllowlistedHash(s) || isPlaceholder(s) {
		return false
	}
	return shannonEntropy(s) >= 3.5
}

func isPlaceholder(s string) bool {
	if s == "" {
		return true
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "${") || strings.Contains(lower, "{{") || strings.Contains(lower, "<") {
		return true
	}
	placeholders := []string{
		"example", "changeme", "placeholder", "your_", "your-",
		"dummy", "sample", "redacted", "xxxx", "0000", "12345678",
		"local_dev", "replace-me", "replace_me",
	}
	for _, p := range placeholders {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	entropy := 0.0
	fTotal := float64(len(s))
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / fTotal
		entropy -= p * math.Log2(p)
	}
	return entropy
}
