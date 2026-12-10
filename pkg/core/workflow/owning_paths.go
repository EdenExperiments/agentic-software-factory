package workflow

import (
	"path"
	"strings"
)

// PathOverlap describes a pair of owning_paths patterns that intersect.
type PathOverlap struct {
	Left  string
	Right string
}

// PathClassification partitions touched repository files into in-scope and out-of-scope paths.
type PathClassification struct {
	InScope    []string
	OutOfScope []string
}

// AllInScope reports whether every touched path matched at least one owning_paths pattern.
func (c PathClassification) AllInScope() bool {
	return len(c.OutOfScope) == 0
}

// NormalizeOwningPath canonicalizes a repository-relative path or glob pattern.
// It converts backslashes to forward slashes, trims surrounding whitespace and
// backticks, removes leading "./" or "/", and cleans redundant slashes.
func NormalizeOwningPath(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.TrimLeft(s, "/")
	if s == "" || s == "." {
		return ""
	}
	hadTrailingSlash := strings.HasSuffix(s, "/")
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	if hadTrailingSlash && !strings.ContainsAny(cleaned, "*?[") {
		return cleaned + "/**"
	}
	return cleaned
}

// OwningPathsOverlap reports whether any normalized pattern in a intersects any
// normalized pattern in b via normalized prefix containment or glob-root intersection.
// It also returns all intersecting pairs.
func OwningPathsOverlap(a, b []string) (bool, []PathOverlap) {
	normA := normalizeSlice(a)
	normB := normalizeSlice(b)
	var overlaps []PathOverlap
	for _, pa := range normA {
		for _, pb := range normB {
			if patternsOverlap(pa, pb) {
				overlaps = append(overlaps, PathOverlap{Left: pa, Right: pb})
			}
		}
	}
	return len(overlaps) > 0, overlaps
}

// ClassifyTouchedPaths partitions touched repository paths into InScope and OutOfScope
// relative to the provided owning_paths patterns.
func ClassifyTouchedPaths(owning, touched []string) PathClassification {
	normOwning := normalizeSlice(owning)
	var result PathClassification
	for _, raw := range touched {
		p := NormalizeOwningPath(raw)
		if p == "" {
			continue
		}
		if matchesAny(normOwning, p) {
			result.InScope = append(result.InScope, p)
		} else {
			result.OutOfScope = append(result.OutOfScope, p)
		}
	}
	return result
}

// MatchesOwningPath reports whether a normalized or raw file path matches a single
// owning_paths pattern (supporting exact paths, directory prefixes, `*`, `?`, `[...]`, and `**`).
func MatchesOwningPath(pattern, filePath string) bool {
	np := NormalizeOwningPath(pattern)
	nf := NormalizeOwningPath(filePath)
	if np == "" || nf == "" {
		return false
	}
	return matchNormalizedPattern(np, nf)
}

func normalizeSlice(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		if n := NormalizeOwningPath(raw); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func matchesAny(normPatterns []string, normFile string) bool {
	for _, pat := range normPatterns {
		if matchNormalizedPattern(pat, normFile) {
			return true
		}
	}
	return false
}

func patternsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	rootA := globRoot(a)
	rootB := globRoot(b)
	if rootA == "" || rootB == "" {
		return true
	}
	if hasSegmentPrefix(rootB, rootA) {
		return true
	}
	return hasSegmentPrefix(rootA, rootB)
}

// globRoot returns the static directory/path prefix before the first glob segment.
func globRoot(pattern string) string {
	idx := strings.IndexAny(pattern, "*?[")
	if idx < 0 {
		return pattern
	}
	prefix := pattern[:idx]
	slash := strings.LastIndex(prefix, "/")
	if slash < 0 {
		return ""
	}
	return prefix[:slash]
}

func hasSegmentPrefix(candidate, prefix string) bool {
	if candidate == prefix {
		return true
	}
	return strings.HasPrefix(candidate, prefix+"/")
}

func matchNormalizedPattern(pattern, filePath string) bool {
	if !strings.ContainsAny(pattern, "*?[") {
		return hasSegmentPrefix(filePath, pattern)
	}
	if !strings.Contains(pattern, "**") {
		matched, err := path.Match(pattern, filePath)
		return err == nil && matched
	}
	patSegs := strings.Split(pattern, "/")
	fileSegs := strings.Split(filePath, "/")
	return matchSegments(patSegs, fileSegs)
}

func matchSegments(patSegs, fileSegs []string) bool {
	if len(patSegs) == 0 {
		return len(fileSegs) == 0
	}
	if patSegs[0] == "**" {
		for len(patSegs) > 1 && patSegs[1] == "**" {
			patSegs = patSegs[1:]
		}
		if len(patSegs) == 1 {
			return true
		}
		for i := 0; i <= len(fileSegs); i++ {
			if matchSegments(patSegs[1:], fileSegs[i:]) {
				return true
			}
		}
		return false
	}
	if len(fileSegs) == 0 {
		return false
	}
	matched, err := path.Match(patSegs[0], fileSegs[0])
	if err != nil || !matched {
		return false
	}
	return matchSegments(patSegs[1:], fileSegs[1:])
}
