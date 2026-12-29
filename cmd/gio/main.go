// Command gio runs the gio S3-compatible object storage server.
//
//	gio server --data ./data --addr :9000
//
// Credentials come from --access-key/--secret-key, or the GIO_ACCESS_KEY and
// GIO_SECRET_KEY environment variables. Without either, gio generates a key
// pair on first start, stores it in the data directory and prints it.
//
// The admin console listens on --console-addr (:9001 by default).
//
// With --cluster and --node-id, the server joins a cluster: metadata is
// replicated with Raft and object bytes are erasure coded across nodes.
//
//	gio cluster status --cluster cluster.json --node http://10.0.0.1:9000
//	gio cluster add    --cluster cluster.json --node ... --id n4 --raft 10.0.0.4:9100 --url http://10.0.0.4:9000
//	gio cluster remove --cluster cluster.json --node ... --id n2
//
// With --engine, blobs are stored by another process that serves the blob
// API (docs/blob-api.md), such as "gio engine".
package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/cluster"
	"github.com/gsoultan/gio/console"
	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/kms"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/metrics"
	"github.com/gsoultan/gio/s3api"
	"github.com/gsoultan/gio/sse"
	"github.com/gsoultan/gio/sts"
	"github.com/gsoultan/gio/users"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	commands := map[string]func([]string) error{"server": runServer, "cluster": runCluster, "engine": runEngine}
	var run func([]string) error
	if len(os.Args) > 1 {
		run = commands[os.Args[1]]
	}
	if run == nil {
		fmt.Fprintln(os.Stderr, "usage: gio server [flags]\n       gio cluster status|add|remove|heal [flags]\n       gio engine [flags]\n\nRun 'gio server -h' for flags.")
		os.Exit(2)
	}
	if err := run(os.Args[2:]); err != nil {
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
	websiteDomains := fs.String("website-domain", "", "comma-separated domains of the static website endpoint: <bucket>.<domain> serves the bucket as a website")
	websiteAddr := fs.String("website-addr", "", "listen address that serves every request as a static website, by Host header; empty disables it")
	accessKey := fs.String("access-key", os.Getenv("GIO_ACCESS_KEY"), "root access key (env GIO_ACCESS_KEY)")
	secretKey := fs.String("secret-key", os.Getenv("GIO_SECRET_KEY"), "root secret key (env GIO_SECRET_KEY)")
	tlsCert := fs.String("tls-cert", "", "TLS certificate file; enables HTTPS with --tls-key")
	tlsKey := fs.String("tls-key", "", "TLS private key file")
	usersFile := fs.String("users", "", "JSON file with extra users: [{\"AccessKey\": \"...\", \"SecretKey\": \"...\"}]")
	masterKeyFile := fs.String("master-key-file", os.Getenv("GIO_MASTER_KEY_FILE"), "file holding the 32-byte encryption master key, raw or base64 (env GIO_MASTER_KEY_FILE); default <data>/master.key, created on first start")
	consoleAddr := fs.String("console-addr", ":9001", "listen address for the admin console; empty disables it")
	lifecycleEvery := fs.Duration("lifecycle-interval", time.Hour, "how often lifecycle rules run; 0 disables them")
	stsFile := fs.String("sts-config", "", "JSON file of STS roles and OIDC providers for AssumeRole and AssumeRoleWithWebIdentity")
	targetsFile := fs.String("targets", "", "JSON file with webhook and replication targets that bucket configurations can name")
	metricsAddr := fs.String("metrics-addr", "", "listen address for Prometheus metrics at /metrics; empty disables them")
	metricsToken := fs.String("metrics-token", os.Getenv("GIO_METRICS_TOKEN"), "bearer token scrapers must send for /metrics (env GIO_METRICS_TOKEN); empty allows any scraper")
	feedEvery := fs.Duration("feed-interval", 2*time.Second, "how often event notifications and replication are sent")
	insecureSSEC := fs.Bool("insecure-ssec", false, "accept SSE-C customer keys over plain HTTP (only behind a TLS-terminating proxy)")
	clusterFile := fs.String("cluster", "", "cluster file; runs this server as a cluster node")
	nodeID := fs.String("node-id", "", "this node's id in the cluster file")
	nodeRaft := fs.String("node-raft", "", "raft host:port of a node joining a cluster that is not in the cluster file")
	nodeURL := fs.String("node-url", "", "S3 URL of a node joining a cluster that is not in the cluster file")
	nodeConsole := fs.String("node-console", "", "console URL of a node joining a cluster that is not in the cluster file")
	nodeShards := fs.String("node-shards", "", "URL at which other nodes reach the gio-node of a node joining a cluster that is not in the cluster file")
	raftBind := fs.String("raft-bind", "", "address the Raft transport listens on; defaults to the node's raft address")
	healEvery := fs.Duration("heal-interval", time.Hour, "how often the cluster leader checks and repairs every object's shards")
	scrubEvery := fs.Duration("scrub-interval", 24*time.Hour, "how often each node verifies its shards' checksums; 0 disables")
	shardStore := fs.String("shard-store", "", "gio-node process that keeps this cluster node's shards and codes its blobs: http://127.0.0.1:9600 or unix:/path/to/socket; default does both in this process")
	engineAddr := fs.String("engine", "", "blob engine in another process: http://host:port or unix:/path/to/socket; default stores blobs under the data directory")
	engineSecret := fs.String("engine-secret-file", os.Getenv("GIO_ENGINE_SECRET_FILE"), "file with the secret shared with the blob engine (env GIO_ENGINE_SECRET_FILE)")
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
	if *clusterFile != "" {
		if *engineAddr != "" {
			return errors.New("--engine is for a single node; a cluster stores blobs on its own nodes")
		}
		// Every node must agree on the root key and the master key.
		if *accessKey == "" || *secretKey == "" {
			return errors.New("cluster mode needs --access-key and --secret-key (or GIO_ACCESS_KEY and GIO_SECRET_KEY), the same on every node")
		}
		if *masterKeyFile == "" {
			return errors.New("cluster mode needs --master-key-file (or GIO_MASTER_KEY_FILE), the same key on every node")
		}
	}
	if *shardStore != "" && *clusterFile == "" {
		return errors.New("--shard-store is for a cluster node; a single node takes --engine")
	}
	creds, generated, err := loadCredentials(*dataDir, *accessKey, *secretKey)
	if err != nil {
		return err
	}
	fileUsers := auth.Static{}
	if *usersFile != "" {
		if err := loadUsers(*usersFile, fileUsers); err != nil {
			return err
		}
	}
	masterKey, err := loadMasterKey(*dataDir, *masterKeyFile, logger)
	if err != nil {
		return err
	}
	store, err := meta.OpenBolt(filepath.Join(*dataDir, "meta.db"), false)
	if err != nil {
		return fmt.Errorf("open metadata: %w", err)
	}
	defer store.Close()
	var eng engine.Engine
	var node *cluster.Node
	if *clusterFile != "" {
		cfg, err := cluster.LoadConfig(*clusterFile)
		if err != nil {
			return err
		}
		if *nodeID == "" {
			return errors.New("--cluster needs --node-id")
		}
		var spec *cluster.NodeSpec
		if *nodeRaft != "" || *nodeURL != "" {
			spec = &cluster.NodeSpec{ID: *nodeID, Raft: *nodeRaft, URL: *nodeURL, Console: *nodeConsole, Shards: *nodeShards}
		}
		scrub := *scrubEvery
		if scrub == 0 {
			scrub = -1
		}
		node, err = cluster.Start(cluster.Options{
			Config: cfg, Self: *nodeID, Spec: spec, DataDir: *dataDir, RaftBind: *raftBind, Store: store,
			Logger: logger, HealInterval: *healEvery, ScrubInterval: scrub, ShardStore: *shardStore,
		})
		if err != nil {
			return err
		}
		defer node.Close()
		eng = node.Blobs
		logger.Info("cluster node started", "node", *nodeID, "data", cfg.Data, "parity", cfg.Parity)
	} else {
		eng, err = openEngine(*engineAddr, *engineSecret, filepath.Join(*dataDir, "engine"))
		if err != nil {
			return err
		}
	}

	keys := &users.Store{Root: creds, File: fileUsers, Meta: store, MasterKey: masterKey}
	issuer := sts.NewIssuer(masterKey)
	var stsCfg *sts.Config
	if *stsFile != "" {
		if stsCfg, err = sts.LoadConfig(*stsFile); err != nil {
			return err
		}
	}
	keyMgr := &kms.Manager{Meta: store, MasterKey: masterKey, Region: *region}
	stsHandler := &sts.Handler{Verifier: &auth.Verifier{Creds: keys, Sessions: issuer, Service: "sts"},
		Issuer: issuer, Config: stsCfg, Logger: logger}
	srv := &s3api.Server{
		KMSKeys: keyMgr,
		KMS: &kms.Handler{Verifier: &auth.Verifier{Creds: keys, Sessions: issuer, Service: "kms"},
			Keys: keyMgr, Logger: logger},
		Engine:            eng,
		Meta:              store,
		Verifier:          &auth.Verifier{Creds: keys, Sessions: issuer},
		STS:               stsHandler,
		Region:            *region,
		Logger:            logger,
		MasterKey:         masterKey,
		AllowInsecureSSEC: *insecureSSEC,
	}
	if node != nil {
		srv.IsLeader = node.IsLeader
		srv.LayoutEpoch = node.LayoutEpoch
		node.OnLayoutChange = srv.TriggerRelayout
	}
	if *targetsFile != "" {
		if srv.Targets, err = s3api.LoadTargets(*targetsFile); err != nil {
			return err
		}
	}
	for _, d := range strings.Split(*domains, ",") {
		if d = strings.TrimSpace(d); d != "" {
			srv.Domains = append(srv.Domains, d)
		}
	}
	for _, d := range strings.Split(*websiteDomains, ",") {
		if d = strings.TrimSpace(d); d != "" {
			srv.WebsiteDomains = append(srv.WebsiteDomains, d)
		}
	}

	var s3Handler http.Handler = srv
	if node != nil {
		s3Handler = node.Handler("s3", srv)
	}
	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           s3Handler,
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

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	srv.StartLifecycle(ctx, *lifecycleEvery)
	srv.StartRelayout(ctx, time.Minute)
	srv.StartFeed(ctx, *feedEvery)

	servers := []*http.Server{httpSrv}
	errc := make(chan error, 4)
	serve := func(s *http.Server) {
		if *tlsCert != "" {
			errc <- s.ListenAndServeTLS(*tlsCert, *tlsKey)
		} else {
			errc <- s.ListenAndServe()
		}
	}
	go serve(httpSrv)
	if *consoleAddr != "" {
		scheme := "http"
		if *tlsCert != "" {
			scheme = "https"
		}
		con := &console.Handler{
			S3: srv, Users: keys, Meta: store, Region: *region, Version: version, STS: stsHandler,
			Endpoint:      scheme + "://" + displayHost(*addr),
			SecureCookies: *tlsCert != "", Logger: logger,
			// Derived from the master key, so sessions survive restarts
			// and work on every node of a cluster.
			SessionKey: deriveKey(masterKey, "gio console session v1"),
		}
		var conHandler http.Handler = con
		if node != nil {
			conHandler = node.Handler("console", con)
		}
		consoleSrv := &http.Server{Addr: *consoleAddr, Handler: conHandler, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
		servers = append(servers, consoleSrv)
		go serve(consoleSrv)
		logger.Info("admin console", "url", scheme+"://"+displayHost(*consoleAddr))
	}

	if *websiteAddr != "" {
		var webHandler http.Handler = srv.WebsiteHandler()
		if node != nil {
			webHandler = node.Handler("s3", webHandler)
		}
		webSrv := &http.Server{Addr: *websiteAddr, Handler: webHandler, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
		servers = append(servers, webSrv)
		go serve(webSrv)
		logger.Info("static website endpoint", "addr", *websiteAddr)
	}

	if *metricsAddr != "" {
		reg := metrics.New()
		reg.RegisterRuntime(version)
		srv.Instrument(reg)
		if node != nil {
			node.Instrument(reg)
		}
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", requireToken(*metricsToken, reg.Handler()))
		metricsSrv := &http.Server{Addr: *metricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, metricsSrv)
		go serve(metricsSrv)
		logger.Info("metrics", "addr", *metricsAddr, "token", *metricsToken != "")
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case s := <-sig:
		logger.Info("shutting down", "signal", s.String())
		stop()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, hs := range servers {
			hs.Shutdown(ctx)
		}
	}
	return nil
}

// requireToken rejects requests without "Authorization: Bearer <token>"
// when token is set.
func requireToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// deriveKey derives a purpose-specific key from the master key.
func deriveKey(master []byte, purpose string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(purpose))
	return m.Sum(nil)
}

// runCluster runs the "gio cluster" administration commands.
func runCluster(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: gio cluster status|add|remove|heal|layout --cluster FILE --node URL [--id ID --raft HOST:PORT --url URL] [--data N --parity M]")
	}
	cmd := args[0]
	fs := flag.NewFlagSet("cluster "+cmd, flag.ExitOnError)
	file := fs.String("cluster", "", "cluster file")
	nodeURL := fs.String("node", "http://localhost:9000", "S3 URL of any cluster node")
	id := fs.String("id", "", "node id (add, remove)")
	raftAddr := fs.String("raft", "", "raft host:port of the node to add")
	url := fs.String("url", "", "S3 URL of the node to add")
	consoleURL := fs.String("console", "", "console URL of the node to add")
	shardsURL := fs.String("shards", "", "URL at which other nodes reach the gio-node of the node to add, if it has one")
	data := fs.Int("data", 0, "data shards per stripe (layout)")
	parity := fs.Int("parity", -1, "parity shards per stripe (layout)")
	fs.Parse(args[1:])
	if *file == "" {
		return errors.New("--cluster is required")
	}
	cfg, err := cluster.LoadConfig(*file)
	if err != nil {
		return err
	}
	a := &cluster.Admin{Config: cfg, URL: *nodeURL}
	var out any
	switch cmd {
	case "status":
		out, err = a.Status()
	case "add":
		out, err = a.Add(cluster.NodeSpec{ID: *id, Raft: *raftAddr, URL: *url, Console: *consoleURL, Shards: *shardsURL})
	case "remove":
		out, err = a.Remove(*id)
	case "heal":
		err = a.Heal()
		out = map[string]string{"heal": "started"}
	case "layout":
		if *data < 1 || *parity < 0 {
			return errors.New("layout needs --data N and --parity M")
		}
		out, err = a.SetLayout(*data, *parity)
	default:
		return fmt.Errorf("unknown cluster command %q", cmd)
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// displayHost turns a listen address into something a browser can open.
func displayHost(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}

// loadMasterKey reads the SSE master key from path, or from
// <data>/master.key, creating that on first start.
func loadMasterKey(dataDir, path string, logger *slog.Logger) ([]byte, error) {
	generated := false
	if path == "" {
		path = filepath.Join(dataDir, "master.key")
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			key := base64.StdEncoding.EncodeToString(sse.NewKey())
			if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
				return nil, err
			}
			generated = true
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read master key: %w", err)
	}
	key := raw
	if len(key) != sse.KeySize {
		key, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil || len(key) != sse.KeySize {
			return nil, fmt.Errorf("master key in %s must be %d raw bytes or their base64", path, sse.KeySize)
		}
	}
	if generated {
		logger.Warn("generated an encryption master key next to the data; keep a copy elsewhere and consider --master-key-file on separate storage", "path", path)
	}
	return key, nil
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
