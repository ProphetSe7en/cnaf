// cnaf-ui serves the CNAF web UI. The bash engine (entrypoint.sh) starts it
// when WEB_UI=true. It reads what the engine writes and reads Docker; it never
// changes a container itself.
package main

import (
	"context"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"cnaf/internal/api"
	"cnaf/internal/core"
	"cnaf/internal/docker"
	"cnaf/internal/utils"
	"cnaf/ui"
)

// Version is set at build time.
var Version = "dev"

func main() {
	log.SetFlags(0)
	log.SetPrefix("cnaf-ui: ")
	api.Version = Version

	port := os.Getenv("WEB_UI_PORT")
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		port = "6065"
	}

	if n := utils.RemoveStaleAtomicTmp("/config", time.Minute); n > 0 {
		log.Printf("removed %d leftover temp file(s) from /config", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := docker.New(docker.DefaultSocket)
	pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
	if err := d.Ping(pingCtx); err != nil {
		log.Fatalf("cannot reach Docker: %v", err)
	}
	pingCancel()

	static, err := fs.Sub(ui.Static, "static")
	if err != nil {
		log.Fatalf("embedded UI: %v", err)
	}

	paths := core.DefaultPaths()
	hub := api.NewHub(ctx, paths.Events, paths.Log)
	hub.FollowDocker(ctx, d)
	srv := &api.Server{
		Docker:       d,
		Paths:        paths,
		Auth:         api.InitAuth(core.UIConfigPath),
		Hub:          hub,
		SettingsPath: core.SettingsFile,
		ReloadFlag:   core.ReloadFlag,
		UIConfigPath: core.UIConfigPath,
	}

	server := &http.Server{
		Addr:              ":" + port,
		Handler:           srv.Handler(ctx, static),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second, // /api/stream lifts this for itself
		IdleTimeout:       120 * time.Second,
	}

	utils.SafeGo("shutdown", func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		cancel()
		sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer scancel()
		_ = server.Shutdown(sctx)
	})

	log.Printf("web UI %s listening on port %s", Version, port)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("%v", err)
	}
}
