/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Command server serves the glossary's MCP tools over the Streamable HTTP
// transport at /mcp. A request must carry GLOSSARY_TOKEN as a Bearer token.
//
// Configuration (env): GLOSSARY_TOKEN (required), LISTEN_ADDR (default
// 127.0.0.1:8080). Serve other hosts only behind TLS, since the token is a
// shared secret.
package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	mcptools "chainguard.dev/driftlessaf/examples/mcp-tools"
	"github.com/chainguard-dev/clog"
	"github.com/sethvargo/go-envconfig"
)

// GLOSSARY_TOKEN is required; enforced in main(). No required tag is used
// here: a package-level MustProcess runs during package init, before TestMain,
// so a required tag panics a same-package test binary before any test runs.
var env = envconfig.MustProcess(context.Background(), &struct {
	Token string `env:"GLOSSARY_TOKEN"` // required; enforced in main()
	Addr  string `env:"LISTEN_ADDR,default=127.0.0.1:8080"`
}{})

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if env.Token == "" {
		clog.FatalContextf(ctx, "GLOSSARY_TOKEN is required")
	}
	verifier, err := mcptools.StaticTokenVerifier(env.Token)
	if err != nil {
		clog.FatalContextf(ctx, "GLOSSARY_TOKEN: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/mcp", mcptools.NewHandler(verifier))
	srv := &http.Server{
		Addr:              env.Addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			clog.ErrorContextf(ctx, "shutting down: %v", err)
		}
	}()

	clog.InfoContextf(ctx, "serving MCP at http://%s/mcp", env.Addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		clog.FatalContextf(ctx, "serving: %v", err)
	}
}
