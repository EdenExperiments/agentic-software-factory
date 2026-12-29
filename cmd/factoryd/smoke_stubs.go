package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
)

const smokeStubETag = `"smoke-etag-v1"`

func (c CLI) execSmokeStub(ctx context.Context, args []string) int {
	mode, listenAddr := "model", "127.0.0.1:19001"
	fs := flag.NewFlagSet("factoryd smoke-stub", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&mode, "mode", mode, "")
	fs.StringVar(&listenAddr, "listen", listenAddr, "")
	if err := fs.Parse(args); err != nil {
		return c.handleFlagError("smoke-stub", err)
	}
	var srv *http.Server
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "model":
		srv = llmproxy.NewModelStubServer(listenAddr)
	case "git":
		srv = &http.Server{Addr: listenAddr, Handler: newGitStubHandler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	default:
		c.writeError(fmt.Sprintf("invalid smoke-stub --mode %q (expected model or git)", mode))
		return 2
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		c.writeError(fmt.Sprintf("listen smoke stub %s: %v", srv.Addr, err))
		return 1
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		c.writeError(err.Error())
		return 1
	}
	return 0
}

func newGitStubHandler() http.Handler {
	mux := http.NewServeMux()
	wJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		wJSON(w, map[string]any{"status": "ok", "service": "gitstub"})
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, _ *http.Request) {
		wJSON(w, map[string]any{"login": "factory-smoke-bot", "id": 1001})
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, _ *http.Request) { wJSON(w, map[string]any{"data": map[string]any{}}) })
	mux.HandleFunc("GET /repos/{owner}/{repo}", func(w http.ResponseWriter, r *http.Request) {
		wJSON(w, map[string]any{"full_name": r.PathValue("owner") + "/" + r.PathValue("repo"), "default_branch": "main", "private": true, "visibility": "private"})
	})
	for _, p := range []string{"/issues", "/pulls", "/issues/comments", "/pulls/comments"} {
		mux.HandleFunc("GET /repos/{owner}/{repo}"+p, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", smokeStubETag)
			if strings.TrimSpace(r.Header.Get("If-None-Match")) == smokeStubETag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			wJSON(w, []any{})
		})
	}
	return mux
}
