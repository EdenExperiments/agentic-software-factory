package reviewengine

import (
	"testing"
)

func TestParseReviewRatings(t *testing.T) {
	body := stringsJoin(
		"Looks mostly good!",
		"review-rating: useful F-01",
		"review-rating: F-02 false_positive reason=\"test fixture\"",
		"- review-rating: sec-hmac:internal/auth/token.go noisy",
		"review-rating: missed note=\"forgot nil check\"",
		"> review-rating: useful F-99",
		"```markdown",
		"review-rating: false_positive F-88",
		"```",
		"~~~",
		"review-rating: noisy F-77",
		"~~~",
		"review-rating: invalid_token",
	)

	got := ParseReviewRatings(body)
	if len(got) != 4 {
		t.Fatalf("got %d ratings (%+v), want 4", len(got), got)
	}
	if got[0].Rating != RatingUseful || got[0].FindingRef != "F-01" {
		t.Errorf("rating[0] = %+v", got[0])
	}
	if got[1].Rating != RatingFalsePositive || got[1].FindingRef != "F-02" || got[1].Note != "test fixture" {
		t.Errorf("rating[1] = %+v", got[1])
	}
	if got[2].Rating != RatingNoisy || got[2].Fingerprint != "sec-hmac:internal/auth/token.go" {
		t.Errorf("rating[2] = %+v", got[2])
	}
	if got[3].Rating != RatingMissed || got[3].Note != "forgot nil check" {
		t.Errorf("rating[3] = %+v", got[3])
	}
}

func TestParseReviewRatingLineVariants(t *testing.T) {
	tests := []struct {
		line       string
		wantOK     bool
		wantRating RatingValue
		wantRef    string
		wantFP     string
	}{
		{"review-rating: helpful", true, RatingUseful, "", ""},
		{"REVIEW-RATING: FP f-03", true, RatingFalsePositive, "F-03", ""},
		{"review-rating: F-04=pedantic", true, RatingNoisy, "F-04", ""},
		{"review-rating: rating=fn fingerprint=bug:a.go", true, RatingMissed, "", "bug:a.go"},
		{"review-rating: ", false, "", "", ""},
		{"> review-rating: useful", false, "", "", ""},
		{"not a rating line", false, "", "", ""},
	}
	for _, tc := range tests {
		got, ok := ParseReviewRatingLine(tc.line)
		if ok != tc.wantOK {
			t.Errorf("line %q: ok=%v, want %v (got=%+v)", tc.line, ok, tc.wantOK, got)
			continue
		}
		if !ok {
			continue
		}
		if got.Rating != tc.wantRating || got.FindingRef != tc.wantRef || got.Fingerprint != tc.wantFP {
			t.Errorf("line %q: got %+v", tc.line, got)
		}
	}
}

func FuzzParseReviewRating(f *testing.F) {
	seeds := []string{
		"review-rating: useful F-01",
		"review-rating: false_positive fingerprint=a:b.go reason=\"quoted\"",
		"```\nreview-rating: noisy F-02\n```",
		"> review-rating: missed",
		"review-rating: F-12=fp note='single quoted'",
		"review-rating: ",
		string([]byte{0xff, 0xfe, 0x00, 'r', 'e', 'v'}),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		ratings := ParseReviewRatings(input)
		for _, r := range ratings {
			if !r.Rating.IsValid() {
				t.Fatalf("returned invalid rating %q for input %q", r.Rating, input)
			}
		}
		if r, ok := ParseReviewRatingLine(input); ok && !r.Rating.IsValid() {
			t.Fatalf("ParseReviewRatingLine returned invalid rating %q", r.Rating)
		}
	})
}

func stringsJoin(lines ...string) string {
	out := ""
	for i, l := range lines {
		if i > 0 {
			out += "\n"
		}
		out += l
	}
	return out
}
