package s3api_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	awssts "github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/sts"
)

// oidcProvider is a minimal OpenID provider: discovery, JWKS and a
// signer for ID tokens.
type oidcProvider struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newOIDCProvider(t *testing.T) *oidcProvider {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &oidcProvider{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"issuer": p.srv.URL, "jwks_uri": p.srv.URL + "/keys"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		enc := base64.RawURLEncoding
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": enc.EncodeToString(key.N.Bytes()), "e": enc.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *oidcProvider) token(t *testing.T, claims map[string]any) string {
	enc := base64.RawURLEncoding
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	body, _ := json.Marshal(claims)
	signed := enc.EncodeToString(hdr) + "." + enc.EncodeToString(body)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + enc.EncodeToString(sig)
}

func stsClient(url, ak, sk string) *awssts.Client {
	opts := awssts.Options{BaseEndpoint: aws.String(url), Region: "us-east-1"}
	if ak != "" {
		opts.Credentials = credentials.NewStaticCredentialsProvider(ak, sk, "")
	}
	return awssts.New(opts)
}

func sessionClient(url string, c *awssts.AssumeRoleOutput) *s3.Client {
	return s3.New(s3.Options{BaseEndpoint: aws.String(url), UsePathStyle: true, Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(*c.Credentials.AccessKeyId, *c.Credentials.SecretAccessKey, *c.Credentials.SessionToken)})
}

func TestSTS(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	idp := newOIDCProvider(t)
	issuer := sts.NewIssuer(make([]byte, 32))
	now := time.Now()
	issuer.Now = func() time.Time { return now }
	verifier := e.h.Verifier
	verifier.Sessions = issuer
	cfg := &sts.Config{
		Providers: []*sts.Provider{{Issuer: idp.srv.URL}},
		Roles: []*sts.Role{
			{Name: "uploader", Owner: "other", Users: []string{testAK},
				Policy: json.RawMessage(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:CreateBucket","s3:PutObject","s3:GetObject","s3:ListBucket"],"Resource":"*"}]}`)},
			{Name: "analysts", Owner: "root", MaxSessionSeconds: 7200,
				WebIdentity: &sts.WebTrust{Issuer: idp.srv.URL, Audiences: []string{"gio"}, Claims: map[string][]string{"groups": {"data-*"}}},
				Policy:      json.RawMessage(`{"Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::reports/*"}]}`)},
		},
	}
	if err := cfg.Check(); err != nil {
		t.Fatal(err)
	}
	e.h.STS = &sts.Handler{Verifier: &auth.Verifier{Creds: verifier.Creds, Sessions: issuer, Service: "sts"},
		Issuer: issuer, Config: cfg, Now: func() time.Time { return now }}

	e.mkBucket("reports")
	e.put("reports", "q1.csv", "revenue")
	e.put("reports", "secret.txt", "no")

	// GetCallerIdentity with long-term keys.
	root := stsClient(e.srv.URL, testAK, testSK)
	id, err := root.GetCallerIdentity(ctx, &awssts.GetCallerIdentityInput{})
	if err != nil || aws.ToString(id.Account) != "root" {
		t.Fatalf("caller identity: %v", err)
	}

	// Temporary credentials for oneself, narrowed by a session policy.
	self, err := root.AssumeRole(ctx, &awssts.AssumeRoleInput{RoleArn: aws.String("arn:gio:iam:::role/self"), RoleSessionName: aws.String("ci-job"),
		Policy: aws.String(`{"Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::reports/q*"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(*self.Credentials.AccessKeyId, sts.AccessKeyPrefix) {
		t.Fatalf("temporary key %q", *self.Credentials.AccessKeyId)
	}
	sc := sessionClient(e.srv.URL, self)
	if out, err := sc.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("reports"), Key: aws.String("q1.csv")}); err != nil {
		t.Fatalf("session read: %v", err)
	} else {
		out.Body.Close()
	}
	if _, err := sc.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("reports"), Key: aws.String("secret.txt")}); errCode(err) != "AccessDenied" {
		t.Fatalf("read outside the session policy: %v", err)
	}
	if _, err := sc.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("reports"), Key: aws.String("q2.csv"), Body: strings.NewReader("x")}); errCode(err) != "AccessDenied" {
		t.Fatalf("write outside the session policy: %v", err)
	}
	if _, err := sc.ListBuckets(ctx, &s3.ListBucketsInput{}); errCode(err) != "AccessDenied" {
		t.Fatalf("ListBuckets outside the session policy: %v", err)
	}
	// Temporary credentials cannot chain into roles.
	sstc := s3StsFrom(e.srv.URL, self)
	if _, err := sstc.AssumeRole(ctx, &awssts.AssumeRoleInput{RoleArn: aws.String("arn:gio:iam::other:role/uploader"), RoleSessionName: aws.String("x1")}); errCode(err) != "AccessDenied" {
		t.Fatalf("role chaining: %v", err)
	}
	// A tampered token is refused.
	bad := *self
	badCreds := *self.Credentials
	badCreds.SessionToken = aws.String(strings.TrimSuffix(*badCreds.SessionToken, (*badCreds.SessionToken)[len(*badCreds.SessionToken)-2:]) + "AA")
	bad.Credentials = &badCreds
	if _, err := sessionClient(e.srv.URL, &bad).ListBuckets(ctx, &s3.ListBucketsInput{}); errCode(err) != "InvalidToken" {
		t.Fatalf("tampered token: %v", err)
	}
	// And so is an expired one.
	now = now.Add(2 * time.Hour)
	if _, err := sc.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("reports"), Key: aws.String("q1.csv")}); errCode(err) != "ExpiredToken" {
		t.Fatalf("expired session: %v", err)
	}
	now = time.Now()

	// A named role acts as its owner.
	if _, err := root.AssumeRole(ctx, &awssts.AssumeRoleInput{RoleArn: aws.String("arn:gio:iam::other:role/missing"), RoleSessionName: aws.String("x1")}); errCode(err) != "AccessDenied" {
		t.Fatalf("unknown role: %v", err)
	}
	if _, err := stsClient(e.srv.URL, "OTHER", "other-secret-key").AssumeRole(ctx, &awssts.AssumeRoleInput{
		RoleArn: aws.String("arn:gio:iam::other:role/uploader"), RoleSessionName: aws.String("x1")}); errCode(err) != "AccessDenied" {
		t.Fatalf("untrusted user: %v", err)
	}
	if _, err := root.AssumeRole(ctx, &awssts.AssumeRoleInput{RoleArn: aws.String("arn:gio:iam::other:role/uploader"),
		RoleSessionName: aws.String("x1"), DurationSeconds: aws.Int32(7200)}); errCode(err) != "ValidationError" {
		t.Fatalf("duration over the role's maximum: %v", err)
	}
	up, err := root.AssumeRole(ctx, &awssts.AssumeRoleInput{RoleArn: aws.String("arn:gio:iam::other:role/uploader"), RoleSessionName: aws.String("deploy")})
	if err != nil {
		t.Fatal(err)
	}
	uc := sessionClient(e.srv.URL, up)
	if _, err := uc.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("uploads")}); err != nil {
		t.Fatal(err)
	}
	if b, err := e.store.GetBucket("uploads"); err != nil || b.Owner != "other" {
		t.Fatalf("bucket created by the role belongs to %q", b.Owner)
	}
	if _, err := uc.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("uploads")}); errCode(err) != "AccessDenied" {
		t.Fatalf("action outside the role policy: %v", err)
	}
	if _, err := uc.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("reports"), Key: aws.String("q1.csv")}); errCode(err) != "AccessDenied" {
		t.Fatalf("role read another account's bucket: %v", err)
	}

	// OIDC login.
	anon := stsClient(e.srv.URL, "", "")
	web := func(claims map[string]any) (*awssts.AssumeRoleWithWebIdentityOutput, error) {
		base := map[string]any{"iss": idp.srv.URL, "sub": "alice", "aud": "gio", "exp": now.Add(time.Hour).Unix(), "iat": now.Unix(),
			"groups": []string{"staff", "data-eng"}}
		for k, v := range claims {
			base[k] = v
		}
		return anon.AssumeRoleWithWebIdentity(ctx, &awssts.AssumeRoleWithWebIdentityInput{RoleArn: aws.String("arn:gio:iam::root:role/analysts"),
			RoleSessionName: aws.String("alice"), WebIdentityToken: aws.String(idp.token(t, base))}, func(o *awssts.Options) {
			o.Credentials = aws.AnonymousCredentials{}
		})
	}
	if _, err := web(map[string]any{"aud": "someone-else"}); errCode(err) != "InvalidIdentityToken" {
		t.Fatalf("wrong audience: %v", err)
	}
	if _, err := web(map[string]any{"groups": []string{"staff"}}); errCode(err) != "AccessDenied" {
		t.Fatalf("claim not trusted: %v", err)
	}
	if _, err := web(map[string]any{"exp": now.Add(-time.Hour).Unix()}); errCode(err) != "ExpiredTokenException" {
		t.Fatalf("expired ID token: %v", err)
	}
	if _, err := web(map[string]any{"iss": "https://evil.example"}); errCode(err) != "InvalidIdentityToken" {
		t.Fatalf("wrong issuer: %v", err)
	}
	wo, err := web(nil)
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(wo.SubjectFromWebIdentityToken) != "alice" {
		t.Fatalf("subject %q", aws.ToString(wo.SubjectFromWebIdentityToken))
	}
	wc := sessionClient(e.srv.URL, &awssts.AssumeRoleOutput{Credentials: wo.Credentials})
	if out, err := wc.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("reports"), Key: aws.String("q1.csv")}); err != nil {
		t.Fatalf("OIDC session read: %v", err)
	} else {
		out.Body.Close()
	}
	if _, err := wc.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("reports"), Key: aws.String("x"), Body: strings.NewReader("x")}); errCode(err) != "AccessDenied" {
		t.Fatalf("OIDC session write: %v", err)
	}
	// A bucket policy can name the role.
	if _, err := e.client.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("reports"), Policy: aws.String(`{"Statement":[
		{"Effect":"Deny","Principal":{"AWS":"arn:gio:iam::root:role/analysts"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::reports/q1.csv"}]}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := wc.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("reports"), Key: aws.String("q1.csv")}); errCode(err) != "AccessDenied" {
		t.Fatalf("bucket policy deny on the role: %v", err)
	}
}

func s3StsFrom(url string, c *awssts.AssumeRoleOutput) *awssts.Client {
	return awssts.New(awssts.Options{BaseEndpoint: aws.String(url), Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(*c.Credentials.AccessKeyId, *c.Credentials.SecretAccessKey, *c.Credentials.SessionToken)})
}
