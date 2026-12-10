package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
)

func newCoAuthorTestServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		calls.Add(1)
		switch r.URL.Path {
		case "/users/octocat":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    583231,
				"login": "octocat",
				"name":  "The Octocat",
				"email": "public@example.com",
			})
		case "/users/nameless":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    9001,
				"login": "nameless",
				"name":  "",
			})
		case "/users/zero-id":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    0,
				"login": "zero-id",
			})
		case "/users/missing":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
}

func TestClient_ResolveCoAuthor(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := newCoAuthorTestServer(t, &calls)
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)

	if _, err := client.ResolveCoAuthor(context.Background(), "   "); err == nil {
		t.Fatal("expected error for blank login")
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for blank login, got %d", calls.Load())
	}

	ca, err := client.ResolveCoAuthor(context.Background(), "octocat")
	if err != nil {
		t.Fatalf("ResolveCoAuthor(octocat): %v", err)
	}
	want := forge.CoAuthor{
		ID:    583231,
		Login: "octocat",
		Name:  "The Octocat",
		Email: "583231+octocat@users.noreply.github.com",
	}
	if ca != want {
		t.Fatalf("ResolveCoAuthor(octocat) = %+v, want %+v", ca, want)
	}

	ca2, err := client.ResolveCoAuthor(context.Background(), "nameless")
	if err != nil {
		t.Fatalf("ResolveCoAuthor(nameless): %v", err)
	}
	if ca2.Name != "nameless" || ca2.Email != "9001+nameless@users.noreply.github.com" {
		t.Fatalf("unexpected nameless CoAuthor: %+v", ca2)
	}
}

func TestClient_ResolveCoAuthor_Errors(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := newCoAuthorTestServer(t, &calls)
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)

	_, err := client.ResolveCoAuthor(context.Background(), "zero-id")
	if err == nil || !strings.Contains(err.Error(), "positive user id") {
		t.Fatalf("expected positive user id error, got %v", err)
	}

	if _, err := client.ResolveCoAuthor(context.Background(), "missing"); !isStatus(err, http.StatusNotFound) {
		t.Fatalf("expected 404 APIError, got %v", err)
	}
}

func TestFormatCoAuthorTrailer(t *testing.T) {
	t.Parallel()

	got := FormatCoAuthorTrailer(forge.CoAuthor{
		ID:    583231,
		Login: "octocat",
		Name:  "The Octocat",
		Email: "583231+octocat@users.noreply.github.com",
	})
	want := "Co-authored-by: The Octocat <583231+octocat@users.noreply.github.com>"
	if got != want {
		t.Fatalf("FormatCoAuthorTrailer = %q, want %q", got, want)
	}

	gotFallback := FormatCoAuthorTrailer(forge.CoAuthor{
		ID:    9001,
		Login: "nameless",
		Email: "9001+nameless@users.noreply.github.com",
	})
	wantFallback := "Co-authored-by: nameless <9001+nameless@users.noreply.github.com>"
	if gotFallback != wantFallback {
		t.Fatalf("FormatCoAuthorTrailer fallback = %q, want %q", gotFallback, wantFallback)
	}
}
