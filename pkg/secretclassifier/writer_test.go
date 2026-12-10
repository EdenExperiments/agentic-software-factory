package secretclassifier

import (
	"bytes"
	"strings"
	"testing"
)

func TestRedactingWriterSplitAtEveryByteOffset(t *testing.T) {
	t.Parallel()

	c := New()
	longLiteral := strings.Repeat("Z9x7", 80) // 320 bytes > MinOverlapBytes
	c.RegisterLiteral("long_ephemeral", longLiteral)

	cases := []struct {
		name   string
		secret string
		rule   string
	}{
		{
			name:   "github_pat",
			secret: syn("ghp_", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"),
			rule:   "github_pat",
		},
		{
			name:   "anthropic_api_key",
			secret: syn("sk-ant-api03-", "abcdefghijklmnopqrstuvwxyz0123456789"),
			rule:   "anthropic_api_key",
		},
		{
			name:   "jwt",
			secret: syn("eyJhbGciOiJIUzI1NiJ9.", "eyJzdWIiOiIxMjM0NTY3ODkwIn0.", "dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"),
			rule:   "jwt",
		},
		{
			name:   "long_registered_literal",
			secret: longLiteral,
			rule:   "registered_literal",
		},
		{
			name:   "private_key_pem",
			secret: syn("-----BEGIN ", "PRIVATE KEY-----\n", strings.Repeat("MIIBVQIBADANBgkqhkiG9w0BAQEFAASCAT8wggE7\n", 12), "-----END ", "PRIVATE KEY-----"),
			rule:   "private_key_pem",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := strings.Repeat("prefix ", 45) + tc.secret + strings.Repeat(" suffix", 45)
			want := "[REDACTED:" + tc.rule + "]"

			for split := 1; split < len(payload); split += 7 {
				var dst bytes.Buffer
				w := NewRedactingWriter(&dst, c)
				if _, err := w.Write([]byte(payload[:split])); err != nil {
					t.Fatalf("Write(part1) error: %v", err)
				}
				if _, err := w.Write([]byte(payload[split:])); err != nil {
					t.Fatalf("Write(part2) error: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close() error: %v", err)
				}
				got := dst.String()
				if strings.Contains(got, tc.secret) {
					t.Fatalf("secret leaked at split=%d", split)
				}
				if !strings.Contains(got, want) {
					t.Fatalf("missing placeholder %q at split=%d", want, split)
				}
			}
		})
	}
}

func TestRedactingWriterByteByByte(t *testing.T) {
	t.Parallel()

	c := New()
	secret := syn("ghp_", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
	payload := "start " + secret + " end"

	var dst bytes.Buffer
	w := NewRedactingWriter(&dst, c)
	for i := 0; i < len(payload); i++ {
		if _, err := w.Write([]byte{payload[i]}); err != nil {
			t.Fatalf("Write(byte %d) error: %v", i, err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush() error: %v", err)
	}
	if got, want := dst.String(), "start [REDACTED:github_pat] end"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRedactingWriterErrors(t *testing.T) {
	t.Parallel()

	wNil := NewRedactingWriter(nil, nil)
	if _, err := wNil.Write([]byte("hello")); err == nil {
		t.Fatal("expected error for nil dst on Write")
	}
	if err := wNil.Flush(); err == nil {
		t.Fatal("expected error for nil dst on Flush")
	}

	var dst bytes.Buffer
	w := NewRedactingWriter(&dst, nil)
	if err := w.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if _, err := w.Write([]byte("after close")); err == nil {
		t.Fatal("expected error for Write after Close")
	}
}
