package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/server"
)

func runServe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", server.DefaultAddr, "listen address (localhost by default; the API spends your GitHub rate limit)")
	cacheDir := fs.String("cache-dir", "", "cache directory (default: user cache dir)")
	noCache := fs.Bool("no-cache", false, "disable the local cache")
	spec := fs.Bool("print-openapi", false, "print the OpenAPI document and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *spec {
		b, err := server.Spec()
		if err != nil {
			fmt.Fprintln(stderr, "serve:", err)
			return 1
		}
		stdout.Write(b)
		return 0
	}
	if *cacheDir == "" {
		*cacheDir = app.DefaultCacheDir()
	}
	ctx, stop := signalContext()
	defer stop()
	fmt.Fprintf(stdout, "buzzsaw serving on http://%s (GET /v1/measure, /v1/diagnose, /v1/panel, /v1/unstick, /v1/size, /openapi.json)\n", *addr)
	if err := server.Serve(ctx, *addr, server.New(server.LiveBackend(*cacheDir, *noCache), server.WithPanelCache(ctx, server.PanelRefreshInterval()))); err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 1
	}
	return 0
}
