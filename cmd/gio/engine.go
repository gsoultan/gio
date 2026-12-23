package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/remote"
	"github.com/gsoultan/gio/internal/nodeauth"
)

// runEngine serves a local blob engine over the blob API, for a gateway
// started with "gio server --engine". It is what the Rust engine replaces.
func runEngine(args []string) error {
	flags := flag.NewFlagSet("engine", flag.ExitOnError)
	dataDir := flags.String("data", "./data/engine", "directory for blobs")
	addr := flags.String("addr", "127.0.0.1:9100", "listen address: host:port, or unix:/path/to/socket")
	secretFile := flags.String("secret-file", os.Getenv("GIO_ENGINE_SECRET_FILE"), "file with the secret shared with the gateway (env GIO_ENGINE_SECRET_FILE)")
	flags.Parse(args)

	secret, err := loadEngineSecret(*secretFile)
	if err != nil {
		return err
	}
	eng, err := engine.NewFS(*dataDir)
	if err != nil {
		return err
	}
	ln, err := listenEngine(*addr)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	srv := &http.Server{
		Handler:           &remote.Handler{Engine: eng, Secret: secret, Logger: logger},
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	logger.Info("gio blob engine starting", "addr", *addr, "data", *dataDir)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(ctx)
}

func listenEngine(addr string) (net.Listener, error) {
	path, ok := strings.CutPrefix(addr, "unix:")
	if !ok {
		return net.Listen("tcp", addr)
	}
	// A socket left by a crash would make the bind fail. Remove it only if
	// nothing answers on it.
	if st, err := os.Lstat(path); err == nil && st.Mode().Type() == fs.ModeSocket {
		if c, err := net.Dial("unix", path); err == nil {
			c.Close()
			return nil, fmt.Errorf("another process is listening on %s", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	return net.Listen("unix", path)
}

func loadEngineSecret(path string) (string, error) {
	if path == "" {
		return "", errors.New("--engine-secret-file (gio server) or --secret-file (gio engine) is required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read engine secret: %w", err)
	}
	secret := strings.TrimSpace(string(raw))
	if len(secret) < nodeauth.MinSecret {
		return "", fmt.Errorf("the engine secret in %s must be at least %d characters", path, nodeauth.MinSecret)
	}
	return secret, nil
}

// openEngine returns the engine a single-node server stores blobs in: the
// one at addr, or files under dir if addr is empty.
func openEngine(addr, secretFile, dir string) (engine.Engine, error) {
	if addr == "" {
		return engine.NewFS(dir)
	}
	secret, err := loadEngineSecret(secretFile)
	if err != nil {
		return nil, err
	}
	return remote.New(addr, secret)
}
