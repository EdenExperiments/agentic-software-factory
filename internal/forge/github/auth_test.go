package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

type mutableClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mutableClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func generateTestRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return key
}

func decodeJWTPart[T any](t *testing.T, encoded string) T {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode jwt part: %v", err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal jwt part: %v", err)
	}
	return out
}

func TestAppAuthProvider_SignJWT(t *testing.T) {
	t.Parallel()

	key := generateTestRSAKey(t)
	fixedNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	provider, err := NewAppAuthProvider(AppAuthConfig{
		AppID:          12345,
		InstallationID: 67890,
		PrivateKey:     key,
		Clock:          core.FixedClock{Time: fixedNow},
	})
	if err != nil {
		t.Fatalf("NewAppAuthProvider: %v", err)
	}

	jwtStr, err := provider.SignJWT()
	if err != nil {
		t.Fatalf("SignJWT: %v", err)
	}

	parts := strings.Split(jwtStr, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT parts, got %d", len(parts))
	}

	hdr := decodeJWTPart[struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}](t, parts[0])
	if hdr.Alg != "RS256" || hdr.Typ != "JWT" {
		t.Fatalf("unexpected header: %+v", hdr)
	}

	claims := decodeJWTPart[struct {
		Iat int64 `json:"iat"`
		Exp int64 `json:"exp"`
		Iss int64 `json:"iss"`
	}](t, parts[1])
	if claims.Iat != fixedNow.Add(-60*time.Second).Unix() {
		t.Fatalf("expected iat=%d, got %d", fixedNow.Add(-60*time.Second).Unix(), claims.Iat)
	}
	if claims.Exp != fixedNow.Add(9*time.Minute).Unix() {
		t.Fatalf("expected exp=%d, got %d", fixedNow.Add(9*time.Minute).Unix(), claims.Exp)
	}
	if claims.Iss != 12345 {
		t.Fatalf("expected iss=12345, got %d", claims.Iss)
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sigBytes); err != nil {
		t.Fatalf("RS256 signature verification failed: %v", err)
	}
}

func newTokenExchangeTestServer(clk *mutableClock, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/99/access_tokens" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "missing bearer", http.StatusUnauthorized)
			return
		}
		n := calls.Add(1)
		exp := clk.Now().Add(60 * time.Minute)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "test-inst-" + string(rune('0'+n)),
			"expires_at": exp.Format(time.RFC3339),
		})
	}))
}

func TestAppAuthProvider_TokenCachingAndRefresh(t *testing.T) {
	t.Parallel()

	key := generateTestRSAKey(t)
	clk := &mutableClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}

	var calls atomic.Int32
	srv := newTokenExchangeTestServer(clk, &calls)
	defer srv.Close()

	provider, err := NewAppAuthProvider(AppAuthConfig{
		AppID:          1,
		InstallationID: 99,
		PrivateKey:     key,
		BaseURL:        srv.URL,
		Clock:          clk,
	})
	if err != nil {
		t.Fatalf("NewAppAuthProvider: %v", err)
	}

	ctx := context.Background()
	first, err := provider.Token(ctx)
	if err != nil {
		t.Fatalf("first Token: %v", err)
	}
	if first != "test-inst-1" {
		t.Fatalf("unexpected first credential: %q", first)
	}

	// Still before expires_at - 5m (at +54m59s).
	clk.Advance(54*time.Minute + 59*time.Second)
	second, err := provider.Token(ctx)
	if err != nil {
		t.Fatalf("second Token: %v", err)
	}
	if second != first || calls.Load() != 1 {
		t.Fatalf("expected cached credential with 1 call, got calls=%d", calls.Load())
	}

	// Cross expires_at - 5m boundary (at +55m00s).
	clk.Advance(1 * time.Second)
	third, err := provider.Token(ctx)
	if err != nil {
		t.Fatalf("third Token: %v", err)
	}
	if third != "test-inst-2" || calls.Load() != 2 {
		t.Fatalf("expected refreshed credential with 2 calls, got %q calls=%d", third, calls.Load())
	}
}

func TestAppAuthProvider_ConcurrentToken(t *testing.T) {
	t.Parallel()

	key := generateTestRSAKey(t)
	clk := &mutableClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "test-cred-concurrent",
			"expires_at": clk.Now().Add(time.Hour).Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	provider, err := NewAppAuthProvider(AppAuthConfig{
		AppID:          1,
		InstallationID: 77,
		PrivateKey:     key,
		BaseURL:        srv.URL,
		Clock:          clk,
	})
	if err != nil {
		t.Fatalf("NewAppAuthProvider: %v", err)
	}

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := provider.Token(context.Background()); err != nil {
				t.Errorf("Token: %v", err)
			}
		}()
	}
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 exchange call under concurrency, got %d", calls.Load())
	}
}

func TestPATAuthProvider(t *testing.T) {
	t.Parallel()

	dummyPAT := strings.Join([]string{"pat", "test", "only"}, "-")
	if _, err := NewPATAuthProvider(PATConfig{
		PersonalAccessToken: dummyPAT,
		AllowPAT:            false,
	}); err == nil {
		t.Fatal("expected error when AllowPAT is false")
	}

	if _, err := NewPATAuthProvider(PATConfig{
		PersonalAccessToken: "   ",
		AllowPAT:            true,
	}); err == nil {
		t.Fatal("expected error when PAT is blank")
	}

	p, err := NewPATAuthProvider(PATConfig{
		PersonalAccessToken: dummyPAT,
		AllowPAT:            true,
	})
	if err != nil {
		t.Fatalf("NewPATAuthProvider: %v", err)
	}
	if !p.Mode().IsPAT() {
		t.Fatal("expected IsPAT() == true")
	}
	if p.InstallationID() != 0 {
		t.Fatalf("expected InstallationID 0, got %d", p.InstallationID())
	}
	val, err := p.Token(context.Background())
	if err != nil || val != dummyPAT {
		t.Fatalf("unexpected PAT result: %q, err=%v", val, err)
	}
}

func TestParseRSAPrivateKeyPEM(t *testing.T) {
	t.Parallel()

	key := generateTestRSAKey(t)

	pkcs1PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	if parsed, err := ParseRSAPrivateKeyPEM(pkcs1PEM); err != nil || parsed.N.Cmp(key.N) != 0 {
		t.Fatalf("PKCS1 parse failed: err=%v", err)
	}

	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	pkcs8PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: pkcs8Bytes,
	})
	if parsed, err := ParseRSAPrivateKeyPEM(pkcs8PEM); err != nil || parsed.N.Cmp(key.N) != 0 {
		t.Fatalf("PKCS8 parse failed: err=%v", err)
	}

	if _, err := ParseRSAPrivateKeyPEM([]byte("not a pem")); err == nil {
		t.Fatal("expected error on invalid PEM")
	}
}

func TestAppAuthProvider_BlocksRedirectsAndPreventsJWTLeak(t *testing.T) {
	t.Parallel()

	key := generateTestRSAKey(t)
	clk := core.FixedClock{Time: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}

	var sinkHits atomic.Int32
	sinkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sinkHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer sinkSrv.Close()

	cases := []struct {
		name         string
		statusCode   int
		sameHost     bool
		customClient bool
	}{
		{name: "302_cross_host_default_client", statusCode: http.StatusFound, sameHost: false},
		{name: "307_cross_host_default_client", statusCode: http.StatusTemporaryRedirect, sameHost: false},
		{name: "308_same_host_default_client", statusCode: http.StatusPermanentRedirect, sameHost: true},
		{name: "301_cross_host_custom_client", statusCode: http.StatusMovedPermanently, sameHost: false, customClient: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sameHostHits atomic.Int32
			var srvURL string
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/stolen" {
					sameHostHits.Add(1)
					w.WriteHeader(http.StatusOK)
					return
				}
				target := sinkSrv.URL + "/capture?token=canary_redirect_query_secret#frag_canary_secret"
				if tc.sameHost {
					target = srvURL + "/stolen?token=canary_redirect_query_secret#frag_canary_secret"
				}
				http.Redirect(w, r, target, tc.statusCode)
			}))
			defer apiSrv.Close()
			srvURL = apiSrv.URL

			var callerClient *http.Client
			if tc.customClient {
				callerClient = &http.Client{Timeout: 5 * time.Second}
			}

			provider, err := NewAppAuthProvider(AppAuthConfig{
				AppID:          12345,
				InstallationID: 67890,
				PrivateKey:     key,
				BaseURL:        apiSrv.URL,
				HTTPClient:     callerClient,
				Clock:          clk,
			})
			if err != nil {
				t.Fatalf("NewAppAuthProvider: %v", err)
			}
			if tc.customClient && callerClient.CheckRedirect != nil {
				t.Fatal("NewAppAuthProvider must clone caller HTTPClient without mutating it")
			}

			_, err = provider.Token(context.Background())
			if !errors.Is(err, ErrRedirectDisallowed) {
				t.Fatalf("expected ErrRedirectDisallowed, got %v", err)
			}
			if strings.Contains(err.Error(), "canary_redirect_query_secret") || strings.Contains(err.Error(), "frag_canary_secret") {
				t.Fatalf("redirect error leaked Location query/fragment secret: %v", err)
			}
			if sameHostHits.Load() != 0 {
				t.Fatalf("redirect target on same host received %d requests, want 0", sameHostHits.Load())
			}
		})
	}

	if sinkHits.Load() != 0 {
		t.Fatalf("cross-host redirect sink received %d requests (JWT leak!), want 0", sinkHits.Load())
	}
}
