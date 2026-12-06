// Command gio runs the gio S3-compatible object storage server.
//
//	gio server --data ./data --addr :9000
//
// Credentials come from --access-key/--secret-key, or the GIO_ACCESS_KEY and
// GIO_SECRET_KEY environment variables. Without either, gio generates a key
// pair on first start, stores it in the data directory and prints it.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3api"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "server" {
		fmt.Fprintln(os.Stderr, "usage: gio server [flags]\n\nRun 'gio server -h' for flags.")
		os.Exit(2)
	}
	if err := runServer(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "gio:", err)
		os.Exit(1)
	}
}

func runServer(args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	dataDir := fs.String("data", "./data", "directory for blobs and metadata")
	addr := fs.String("addr", ":9000", "listen address")
	region := fs.String("region", "us-east-1", "region reported to clients")
	domains := fs.String("domain", "", "comma-separated domains for virtual-hosted-style requests, e.g. s3.example.com")
	accessKey := fs.String("access-key", os.Getenv("GIO_ACCESS_KEY"), "root access key (env GIO_ACCESS_KEY)")
	secretKey := fs.String("secret-key", os.Getenv("GIO_SECRET_KEY"), "root secret key (env GIO_SECRET_KEY)")
	tlsCert := fs.String("tls-cert", "", "TLS certificate file; enables HTTPS with --tls-key")
	tlsKey := fs.String("tls-key", "", "TLS private key file")
	usersFile := fs.String("users", "", "JSON file with extra users: [{\"AccessKey\": \"...\", \"SecretKey\": \"...\"}]")
	verbose := fs.Bool("v", false, "log every request")
	fs.Parse(args)

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		return err
	}
	creds, generated, err := loadCredentials(*dataDir, *accessKey, *secretKey)
	if err != nil {
		return err
	}
	users := auth.Static{creds.AccessKey: creds}
	if *usersFile != "" {
		if err := loadUsers(*usersFile, users); err != nil {
			return err
		}
	}
	eng, err := engine.NewFS(filepath.Join(*dataDir, "engine"))
	if err != nil {
		return err
	}
	store, err := meta.OpenBolt(filepath.Join(*dataDir, "meta.db"), false)
	if err != nil {
		return fmt.Errorf("open metadata: %w", err)
	}
	defer store.Close()

	srv := &s3api.Server{
		Engine:   eng,
		Meta:     store,
		Verifier: &auth.Verifier{Creds: users},
		Region:   *region,
		Logger:   logger,
	}
	for _, d := range strings.Split(*domains, ",") {
		if d = strings.TrimSpace(d); d != "" {
			srv.Domains = append(srv.Domains, d)
		}
	}

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	logger.Info("gio S3 server starting", "addr", *addr, "data", *dataDir, "region", *region)
	if generated {
		fmt.Fprintf(os.Stderr, "\nGenerated root credentials (saved in %s):\n  access key: %s\n  secret key: %s\n\n",
			filepath.Join(*dataDir, "credentials.json"), creds.AccessKey, creds.SecretKey)
	} else {
		logger.Info("using root access key", "access_key", creds.AccessKey)
	}

	errc := make(chan error, 1)
	go func() {
		if *tlsCert != "" {
			errc <- httpSrv.ListenAndServeTLS(*tlsCert, *tlsKey)
		} else {
			errc <- httpSrv.ListenAndServe()
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case s := <-sig:
		logger.Info("shutting down", "signal", s.String())
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return httpSrv.Shutdown(ctx)
	}
	return nil
}

// loadCredentials returns the root key pair: from flags or env if set,
// else from <data>/credentials.json, else newly generated and saved there.
func loadCredentials(dataDir, ak, sk string) (auth.Credentials, bool, error) {
	if ak != "" || sk != "" {
		if ak == "" || sk == "" {
			return auth.Credentials{}, false, errors.New("set both access key and secret key")
		}
		if len(sk) < 8 {
			return auth.Credentials{}, false, errors.New("secret key must be at least 8 characters")
		}
		return auth.Credentials{AccessKey: ak, SecretKey: sk, Owner: ak}, false, nil
	}
	path := filepath.Join(dataDir, "credentials.json")
	if data, err := os.ReadFile(path); err == nil {
		var c auth.Credentials
		if err := json.Unmarshal(data, &c); err != nil {
			return c, false, fmt.Errorf("read %s: %w", path, err)
		}
		return c, false, nil
	}
	c := auth.Credentials{AccessKey: "GIO" + randString(17), SecretKey: randString(40)}
	c.Owner = c.AccessKey
	data, _ := json.MarshalIndent(c, "", "  ")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return c, false, err
	}
	return c, true, nil
}

func randString(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	s := strings.ToUpper(base64.RawStdEncoding.EncodeToString(b))
	s = strings.NewReplacer("+", "", "/", "").Replace(s)
	for len(s) < n {
		s += "0"
	}
	return s[:n]
}

// loadUsers adds the users in a JSON file to users. Each user owns the
// buckets it creates and cannot see other users' buckets.
func loadUsers(path string, users auth.Static) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var list []auth.Credentials
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	for _, c := range list {
		if c.AccessKey == "" || len(c.SecretKey) < 8 {
			return fmt.Errorf("%s: every user needs an AccessKey and a SecretKey of at least 8 characters", path)
		}
		if c.Owner == "" {
			c.Owner = c.AccessKey
		}
		users[c.AccessKey] = c
	}
	return nil
}
