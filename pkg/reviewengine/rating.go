package reviewengine

import (
	"regexp"
	"strings"
)

// RatingValue represents a canonical human review-rating feedback signal.
type RatingValue string

const (
	RatingUseful        RatingValue = "useful"
	RatingFalsePositive RatingValue = "false_positive"
	RatingNoisy         RatingValue = "noisy"
	RatingMissed        RatingValue = "missed"
)

// IsValid reports whether r is a recognized canonical RatingValue.
func (r RatingValue) IsValid() bool {
	switch r {
	case RatingUseful, RatingFalsePositive, RatingNoisy, RatingMissed:
		return true
	default:
		return false
	}
}

// ReviewRating holds a single parsed `review-rating:` directive from a PR comment.
type ReviewRating struct {
	Rating      RatingValue `json:"rating"`
	FindingRef  string      `json:"finding_ref,omitempty"`
	Fingerprint string      `json:"fingerprint,omitempty"`
	Note        string      `json:"note,omitempty"`
	RawLine     string      `json:"raw_line"`
}

const maxRatingScanBytes = 64 * 1024

var (
	ratingPrefixRE = regexp.MustCompile(`(?i)^\s*(?:[-*]\s+)?review-rating:\s*(.+?)\s*$`)
	findingIDRE    = regexp.MustCompile(`^[Ff]-\d+$`)
	kvPairRE       = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_-]*)=("[^"]*"|'[^']*'|[^\s]+)`)
)

// ParseReviewRatings scans a Markdown comment body for `review-rating:` lines,
// skipping fenced code blocks (``` / ~~~) and blockquotes (> ...).
func ParseReviewRatings(body string) []ReviewRating {
	if len(body) > maxRatingScanBytes {
		body = body[:maxRatingScanBytes]
	}
	var (
		out      []ReviewRating
		inFence  bool
		fenceCh  byte
		fenceLen int
	)

	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimLeft(line, " \t")

		if nextIn, nextCh, nextLen, handled := trackFence(trimmed, inFence, fenceCh, fenceLen); handled {
			inFence, fenceCh, fenceLen = nextIn, nextCh, nextLen
			continue
		}
		if inFence || strings.HasPrefix(trimmed, ">") {
			continue
		}
		if rating, ok := ParseReviewRatingLine(line); ok {
			out = append(out, rating)
		}
	}
	return out
}

// ParseReviewRatingLine parses a single line containing a `review-rating:` directive.
// It returns (rating, true) on valid directives and (zero, false) otherwise.
func ParseReviewRatingLine(line string) (ReviewRating, bool) {
	trimmed := strings.TrimSuffix(line, "\r")
	if strings.HasPrefix(strings.TrimLeft(trimmed, " \t"), ">") {
		return ReviewRating{}, false
	}
	m := ratingPrefixRE.FindStringSubmatch(trimmed)
	if len(m) != 2 {
		return ReviewRating{}, false
	}
	payload := strings.TrimSpace(m[1])
	if payload == "" {
		return ReviewRating{}, false
	}

	out := ReviewRating{RawLine: strings.TrimSpace(trimmed)}
	rest := extractKeyValues(payload, &out)
	for _, tok := range strings.Fields(rest) {
		consumeRatingToken(tok, &out)
	}
	if !out.Rating.IsValid() {
		return ReviewRating{}, false
	}
	return out, true
}

func trackFence(trimmed string, inFence bool, fenceCh byte, fenceLen int) (bool, byte, int, bool) {
	if len(trimmed) < 3 {
		return inFence, fenceCh, fenceLen, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return inFence, fenceCh, fenceLen, false
	}
	count := 0
	for count < len(trimmed) && trimmed[count] == ch {
		count++
	}
	if count < 3 {
		return inFence, fenceCh, fenceLen, false
	}
	if !inFence {
		return true, ch, count, true
	}
	if ch == fenceCh && count >= fenceLen && strings.TrimSpace(trimmed[count:]) == "" {
		return false, 0, 0, true
	}
	return inFence, fenceCh, fenceLen, false
}

func extractKeyValues(payload string, out *ReviewRating) string {
	idxs := kvPairRE.FindAllStringSubmatchIndex(payload, -1)
	if len(idxs) == 0 {
		return payload
	}
	var b strings.Builder
	last := 0
	for _, idx := range idxs {
		b.WriteString(payload[last:idx[0]])
		b.WriteByte(' ')
		key := strings.ToLower(payload[idx[2]:idx[3]])
		val := unquoteSimple(payload[idx[4]:idx[5]])
		applyKV(key, val, out)
		last = idx[1]
	}
	b.WriteString(payload[last:])
	return b.String()
}

func applyKV(key, val string, out *ReviewRating) {
	switch key {
	case "rating":
		if rv, ok := normalizeRatingValue(val); ok {
			out.Rating = rv
		}
	case "finding", "id", "ref":
		if out.FindingRef == "" {
			out.FindingRef = val
		}
	case "fingerprint", "fp":
		if out.Fingerprint == "" {
			out.Fingerprint = val
		}
	case "note", "reason", "comment":
		out.Note = appendNote(out.Note, val)
	default:
		if findingIDRE.MatchString(key) {
			if out.FindingRef == "" {
				out.FindingRef = strings.ToUpper(key)
			}
			if rv, ok := normalizeRatingValue(val); ok && out.Rating == "" {
				out.Rating = rv
			}
		}
	}
}

func consumeRatingToken(tok string, out *ReviewRating) {
	clean := strings.Trim(tok, ",;")
	if clean == "" {
		return
	}
	if rv, ok := normalizeRatingValue(clean); ok && out.Rating == "" {
		out.Rating = rv
		return
	}
	if findingIDRE.MatchString(clean) && out.FindingRef == "" {
		out.FindingRef = strings.ToUpper(clean)
		return
	}
	if strings.Contains(clean, ":") && out.Fingerprint == "" {
		out.Fingerprint = clean
		return
	}
	out.Note = appendNote(out.Note, clean)
}

func normalizeRatingValue(raw string) (RatingValue, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "useful", "helpful", "accurate", "good", "valid", "tp", "true_positive", "true-positive":
		return RatingUseful, true
	case "false_positive", "false-positive", "falsepositive", "fp", "wrong", "invalid":
		return RatingFalsePositive, true
	case "noisy", "nit", "nitpick", "pedantic", "spam":
		return RatingNoisy, true
	case "missed", "miss", "fn", "false_negative", "false-negative", "missed_bug", "missed-bug":
		return RatingMissed, true
	default:
		return "", false
	}
}

func unquoteSimple(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func appendNote(existing, next string) string {
	n := strings.TrimSpace(next)
	if n == "" {
		return existing
	}
	if existing == "" {
		return n
	}
	return existing + " " + n
}
