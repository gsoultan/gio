package cluster_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/cluster"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3api"
)

const (
	ak = "CLUSTERTESTKEY"
	sk = "cluster-test-secret-0123456789"
)

type tnode struct {
	spec  cluster.NodeSpec
	dir   string
	node  *cluster.Node
	store *meta.Bolt
	srv   *s3api.Server
	http  *http.Server
	ln    net.Listener
	// sidecar is the gio-node process with the node's shards, if any.
	sidecar *exec.Cmd
}

type tcluster struct {
	t     *testing.T
	cfg   *cluster.Config
	nodes map[string]*tnode
}

func freeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func logger() *slog.Logger {
	level := slog.LevelError
	if os.Getenv("GIO_TEST_LOG") != "" {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func newCluster(t *testing.T, n int) *tcluster {
	c := &tcluster{t: t, nodes: map[string]*tnode{},
		cfg: &cluster.Config{Secret: strings.Repeat("s", 40), Data: 2, Parity: 1}}
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("n%d", i)
		spec := cluster.NodeSpec{ID: id, Raft: freeAddr(t), URL: "http://" + freeAddr(t)}
		c.cfg.Nodes = append(c.cfg.Nodes, spec)
		c.nodes[id] = &tnode{spec: spec, dir: t.TempDir()}
	}
	for id := range c.nodes {
		c.start(id, nil)
	}
	t.Cleanup(func() {
		for id := range c.nodes {
			c.stop(id)
		}
	})
	c.waitLeader()
	return c
}

// startSidecar starts gio-node, the shard store in Rust, for every second node
// if GIO_NODE names its binary. Every test here then runs on a mixed cluster.
func (c *tcluster) startSidecar(id string) string {
	bin := os.Getenv("GIO_NODE")
	if bin == "" || (id[len(id)-1]-'0')%2 != 0 {
		return ""
	}
	tn := c.nodes[id]
	secret := filepath.Join(tn.dir, "secret")
	if err := os.WriteFile(secret, []byte(c.cfg.Secret), 0o600); err != nil {
		c.t.Fatal(err)
	}
	url, cmd := cluster.StartGioNode(c.t, bin, filepath.Join(tn.dir, "cluster"), secret)
	tn.sidecar = cmd
	return url
}

func (c *tcluster) start(id string, spec *cluster.NodeSpec) {
	t := c.t
	tn := c.nodes[id]
	store, err := meta.OpenBolt(filepath.Join(tn.dir, "meta.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	node, err := cluster.Start(cluster.Options{Config: c.cfg, Self: id, Spec: spec, DataDir: tn.dir, Store: store,
		Logger: logger(), NoSync: true, FastRaft: true, HealInterval: time.Hour, ScrubInterval: -1, GCGrace: time.Nanosecond, ShardStore: c.startSidecar(id)})
	if err != nil {
		t.Fatal(err)
	}
	srv := &s3api.Server{
		Engine: node.Engine, Meta: store, Logger: logger(), IsLeader: node.IsLeader, LayoutEpoch: node.LayoutEpoch,
		Verifier:  &auth.Verifier{Creds: auth.Static{ak: {AccessKey: ak, SecretKey: sk, Owner: "root"}}},
		MasterKey: bytes.Repeat([]byte{9}, 32),
	}
	ln, err := net.Listen("tcp", strings.TrimPrefix(tn.spec.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: node.Handler("s3", srv)}
	go hs.Serve(ln)
	tn.node, tn.store, tn.srv, tn.http, tn.ln = node, store, srv, hs, ln
}

// stop shuts a node down hard: listeners close, in-flight work is cut.
func (c *tcluster) stop(id string) {
	tn := c.nodes[id]
	if tn.node == nil {
		return
	}
	tn.http.Close()
	tn.node.Close()
	tn.store.Close()
	tn.node = nil
	if tn.sidecar != nil {
		tn.sidecar.Process.Kill()
		tn.sidecar.Wait()
		tn.sidecar = nil
	}
}

func (c *tcluster) waitLeader() string {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for id, tn := range c.nodes {
			if tn.node != nil && tn.node.IsLeader() {
				// The leader writes the member list right after winning.
				if raw, _ := tn.store.GetConfig("cluster.members"); raw != nil {
					return id
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	c.t.Fatal("no leader")
	return ""
}

func (c *tcluster) follower() string {
	for id, tn := range c.nodes {
		if tn.node != nil && !tn.node.IsLeader() {
			return id
		}
	}
	c.t.Fatal("no follower")
	return ""
}

func (c *tcluster) client(id string) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint: aws.String(c.nodes[id].spec.URL), UsePathStyle: true, Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(ak, sk, ""),
		Retryer:     aws.NopRetryer{},
	})
}

func put(t *testing.T, cl *s3.Client, bucket, key string, data []byte) {
	t.Helper()
	var err error
	for i := 0; i < 50; i++ { // retry across a leader election
		_, err = cl.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(data)})
		if err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("put %s: %v", key, err)
}

func get(t *testing.T, cl *s3.Client, bucket, key string) []byte {
	t.Helper()
	var err error
	for i := 0; i < 50; i++ {
		var out *s3.GetObjectOutput
		out, err = cl.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err == nil {
			b, rerr := io.ReadAll(out.Body)
			out.Body.Close()
			if rerr == nil {
				return b
			}
			err = rerr
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("get %s: %v", key, err)
	return nil
}

func random(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func shardCount(c *tcluster) map[string]int {
	out := map[string]int{}
	for id, tn := range c.nodes {
		if tn.node == nil {
			continue
		}
		st := tn.node.Status()
		_ = st
		matches, _ := filepath.Glob(filepath.Join(tn.dir, "cluster", "shards", "*", "*"))
		out[id] = len(matches)
	}
	return out
}

func TestClusterSurvivesNodeLoss(t *testing.T) {
	c := newCluster(t, 3)
	ctx := context.Background()
	f := c.follower()
	cl := c.client(f) // through a follower: requests are forwarded to the leader
	if _, err := cl.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("data")}); err != nil {
		t.Fatal(err)
	}
	objects := map[string][]byte{
		"small.txt": []byte("hello cluster"),
		"big.bin":   random(3<<20 + 12345),
		"mid.bin":   random(200 << 10),
	}
	for k, v := range objects {
		put(t, cl, "data", k, v)
	}
	// Every node serves every object.
	for id := range c.nodes {
		for k, v := range objects {
			if got := get(t, c.client(id), "data", k); !bytes.Equal(got, v) {
				t.Fatalf("node %s: %s mismatch", id, k)
			}
		}
	}
	// Metadata reached every node's local store.
	for id, tn := range c.nodes {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := tn.store.GetObject("data", "big.bin", ""); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("node %s never applied the write", id)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Kill the leader: a new one is elected and nothing is lost.
	old := c.waitLeader()
	c.stop(old)
	newLeader := c.waitLeader()
	if newLeader == old {
		t.Fatal("leader did not change")
	}
	var alive string
	for id, tn := range c.nodes {
		if tn.node != nil {
			alive = id
		}
	}
	for k, v := range objects {
		if got := get(t, c.client(alive), "data", k); !bytes.Equal(got, v) {
			t.Fatalf("after losing %s: %s mismatch", old, k)
		}
	}
	// Writes go on with one node down.
	late := random(1<<20 + 99)
	put(t, c.client(alive), "data", "late.bin", late)

	// The node comes back and the healer gives it its shards.
	c.start(old, nil)
	c.waitLeader()
	leader := c.nodes[c.waitLeader()].node
	deadline := time.Now().Add(20 * time.Second)
	for {
		leader.TriggerHeal()
		time.Sleep(300 * time.Millisecond)
		rep := leader.LastHeal()
		counts := shardCount(c)
		if rep.Failed == 0 && rep.Missing == 0 && len(rep.NodesDown) == 0 && counts[old] > 0 && rep.Rebuilt+rep.Copied > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("healer did not repair %s: %+v %v", old, rep, counts)
		}
	}
	if got := get(t, c.client(old), "data", "late.bin"); !bytes.Equal(got, late) {
		t.Fatal("late object mismatch")
	}
	// Now any other node can go and the late object still reads.
	for id, tn := range c.nodes {
		if id != old && !tn.node.IsLeader() {
			c.stop(id)
			break
		}
	}
	if got := get(t, c.client(old), "data", "late.bin"); !bytes.Equal(got, late) {
		t.Fatal("late object lost after a second, different node failed")
	}
}

func TestClusterAddAndRemoveNodes(t *testing.T) {
	c := newCluster(t, 3)
	ctx := context.Background()
	leaderID := c.waitLeader()
	cl := c.client(leaderID)
	if _, err := cl.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("grow")}); err != nil {
		t.Fatal(err)
	}
	objects := map[string][]byte{}
	for i := 0; i < 12; i++ {
		k := fmt.Sprintf("obj-%02d", i)
		objects[k] = random(150<<10 + i)
		put(t, cl, "grow", k, objects[k])
	}

	// Let the log compact, so n4 is caught up from a snapshot.
	time.Sleep(time.Second)
	// Add n4: shards move onto it.
	spec := cluster.NodeSpec{ID: "n4", Raft: freeAddr(t), URL: "http://" + freeAddr(t)}
	c.nodes["n4"] = &tnode{spec: spec, dir: t.TempDir()}
	c.start("n4", &spec)
	leader := c.nodes[leaderID].node
	if err := leader.AddMember(spec); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for shardCount(c)["n4"] == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no shards moved to n4: %+v", leader.LastHeal())
		}
		leader.TriggerHeal()
		time.Sleep(200 * time.Millisecond)
	}
	for k, v := range objects {
		if got := get(t, c.client("n4"), "grow", k); !bytes.Equal(got, v) {
			t.Fatalf("%s mismatch after adding n4", k)
		}
	}

	// Remove a follower that is not n4: it is drained, then dropped.
	var victim string
	for _, id := range []string{"n1", "n2", "n3"} {
		if id != leaderID {
			victim = id
			break
		}
	}
	if err := leader.RemoveMember(victim); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		leader.TriggerHeal()
		time.Sleep(200 * time.Millisecond)
		gone := true
		for _, m := range leader.Members().Nodes {
			if m.ID == victim {
				gone = false
			}
		}
		if gone && shardCount(c)[victim] == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s not drained: %+v %v", victim, leader.LastHeal(), shardCount(c))
		}
	}
	c.stop(victim)
	for k, v := range objects {
		if got := get(t, c.client("n4"), "grow", k); !bytes.Equal(got, v) {
			t.Fatalf("%s mismatch after removing %s", k, victim)
		}
	}
}

func TestClusterChangeLayout(t *testing.T) {
	c := newCluster(t, 4)
	ctx := context.Background()
	leaderID := c.waitLeader()
	cl := c.client(leaderID)
	if _, err := cl.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("wide")}); err != nil {
		t.Fatal(err)
	}
	objects := map[string][]byte{}
	for i := 0; i < 6; i++ {
		k := fmt.Sprintf("obj-%02d", i)
		objects[k] = random(300<<10 + i)
		put(t, cl, "wide", k, objects[k])
	}
	enc := random(200 << 10)
	if _, err := cl.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("wide"), Key: aws.String("sealed"),
		Body: bytes.NewReader(enc), ServerSideEncryption: "AES256"}); err != nil {
		t.Fatal(err)
	}
	objects["sealed"] = enc
	total := func() int {
		n := 0
		for _, v := range shardCount(c) {
			n += v
		}
		return n
	}
	if got := total(); got != 7*3 {
		t.Fatalf("2+1 layout: %d shards, want %d", got, 7*3)
	}

	// Change the layout through any node's admin API.
	admin := &cluster.Admin{Config: c.cfg, URL: c.nodes[c.follower()].spec.URL}
	m, err := admin.SetLayout(2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if m.Data != 2 || m.Parity != 2 || m.LayoutEpoch != 1 {
		t.Fatalf("members after layout change: %+v", m)
	}
	if _, err := admin.SetLayout(0, 1); err == nil {
		t.Fatal("accepted 0 data shards")
	}
	// The follower answering status learns the layout through Raft.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := admin.Status()
		if err == nil && st.Data == 2 && st.Parity == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status: %+v %v", st, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// New objects use the new layout at once.
	fresh := random(300 << 10)
	put(t, cl, "wide", "fresh", fresh)
	objects["fresh"] = fresh
	if got := total(); got != 7*3+4 {
		t.Fatalf("new object: %d shards, want %d", got, 7*3+4)
	}

	// The leader rewrites the rest.
	srv := c.nodes[leaderID].srv
	if !srv.RelayoutPending() {
		t.Fatal("no relayout pending")
	}
	rs, err := srv.RunRelayout(ctx)
	if err != nil || rs.Rewritten != 7 || rs.Failed != 0 || rs.Epoch != 1 {
		t.Fatalf("relayout: %+v %v", rs, err)
	}
	if srv.RelayoutPending() {
		t.Fatal("relayout still pending after a clean pass")
	}
	if got := total(); got != 8*4 {
		t.Fatalf("after relayout: %d shards, want %d", got, 8*4)
	}
	for k, v := range objects {
		if got := get(t, c.client(c.follower()), "wide", k); !bytes.Equal(got, v) {
			t.Fatalf("%s mismatch after relayout", k)
		}
	}
	if rs, err := srv.RunRelayout(ctx); err != nil || rs.Rewritten != 0 {
		t.Fatalf("second pass: %+v %v", rs, err)
	}
}
