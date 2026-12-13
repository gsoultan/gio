package s3api_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestCORS(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("assets")
	preflight := func(origin, method, headers string) *http.Response {
		req, _ := http.NewRequest(http.MethodOptions, e.srv.URL+"/assets/app.js", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("Access-Control-Request-Method", method)
		if headers != "" {
			req.Header.Set("Access-Control-Request-Headers", headers)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if r := preflight("https://app.example.com", "GET", ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("no CORS config: %d", r.StatusCode)
	}
	if _, err := e.client.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: aws.String("assets")}); errCode(err) != "NoSuchCORSConfiguration" {
		t.Fatalf("get missing: %v", err)
	}
	_, err := e.client.PutBucketCors(ctx, &s3.PutBucketCorsInput{Bucket: aws.String("assets"), CORSConfiguration: &types.CORSConfiguration{
		CORSRules: []types.CORSRule{{
			AllowedOrigins: []string{"https://*.example.com"},
			AllowedMethods: []string{"GET", "PUT"},
			AllowedHeaders: []string{"content-type", "x-amz-*"},
			ExposeHeaders:  []string{"ETag"},
			MaxAgeSeconds:  aws.Int32(600),
		}, {
			AllowedOrigins: []string{"*"},
			AllowedMethods: []string{"GET"},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.client.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: aws.String("assets")})
	if err != nil || len(got.CORSRules) != 2 || got.CORSRules[0].AllowedOrigins[0] != "https://*.example.com" {
		t.Fatalf("get: %+v %v", got, err)
	}
	r := preflight("https://app.example.com", "PUT", "Content-Type, X-Amz-Date")
	if r.StatusCode != http.StatusOK || r.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		r.Header.Get("Access-Control-Max-Age") != "600" || !strings.Contains(r.Header.Get("Access-Control-Allow-Methods"), "PUT") ||
		r.Header.Get("Access-Control-Allow-Headers") != "Content-Type, X-Amz-Date" {
		t.Fatalf("preflight: %d %v", r.StatusCode, r.Header)
	}
	if r := preflight("https://app.example.com", "PUT", "authorization-x"); r.StatusCode != http.StatusForbidden {
		t.Fatalf("header not allowed: %d", r.StatusCode)
	}
	if r := preflight("https://evil.test", "PUT", ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("origin not allowed: %d", r.StatusCode)
	}
	if r := preflight("https://evil.test", "GET", ""); r.StatusCode != http.StatusOK || r.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("wildcard rule: %d %v", r.StatusCode, r.Header)
	}
	if r := preflight("", "GET", ""); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("no origin: %d", r.StatusCode)
	}

	// Simple requests carry the headers too, even when they fail.
	e.put("assets", "app.js", "js")
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/assets/app.js", nil)
	req.Header.Set("Origin", "https://app.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		resp.Header.Get("Access-Control-Expose-Headers") != "ETag" {
		t.Fatalf("simple request: %d %v", resp.StatusCode, resp.Header)
	}

	if _, err := e.client.DeleteBucketCors(ctx, &s3.DeleteBucketCorsInput{Bucket: aws.String("assets")}); err != nil {
		t.Fatal(err)
	}
	if r := preflight("https://app.example.com", "GET", ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("after delete: %d", r.StatusCode)
	}
	_, err = e.client.PutBucketCors(ctx, &s3.PutBucketCorsInput{Bucket: aws.String("assets"), CORSConfiguration: &types.CORSConfiguration{
		CORSRules: []types.CORSRule{{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"PATCH"}}}}})
	if errCode(err) != "InvalidRequest" {
		t.Fatalf("bad method: %v", err)
	}
}

func TestWebsite(t *testing.T) {
	e := newEnv(t)
	e.h.WebsiteDomains = []string{"web.test"}
	ctx := context.Background()
	e.mkBucket("site")
	e.put("site", "index.html", "home")
	e.put("site", "docs/index.html", "docs home")
	e.put("site", "404.html", "not here")
	e.put("site", "secret/index.html", "hidden")
	_, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("site"), Key: aws.String("old"),
		Body: strings.NewReader(""), WebsiteRedirectLocation: aws.String("/docs/")})
	if err != nil {
		t.Fatal(err)
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	visit := func(path string) (int, string, http.Header) {
		req, _ := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
		req.Host = "site.web.test"
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	if code, body, _ := visit("/"); code != http.StatusNotFound || !strings.Contains(body, "NoSuchWebsiteConfiguration") {
		t.Fatalf("no website config: %d %s", code, body)
	}
	_, err = e.client.PutBucketWebsite(ctx, &s3.PutBucketWebsiteInput{Bucket: aws.String("site"), WebsiteConfiguration: &types.WebsiteConfiguration{
		IndexDocument: &types.IndexDocument{Suffix: aws.String("index.html")},
		ErrorDocument: &types.ErrorDocument{Key: aws.String("404.html")},
		RoutingRules: []types.RoutingRule{{
			Condition: &types.Condition{KeyPrefixEquals: aws.String("blog/")},
			Redirect:  &types.Redirect{HostName: aws.String("blog.example.com"), ReplaceKeyPrefixWith: aws.String("posts/")},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	// Objects are private until a policy makes them public.
	if code, _, _ := visit("/"); code != http.StatusForbidden {
		t.Fatalf("private site: %d", code)
	}
	_, err = e.client.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("site"), Policy: aws.String(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::site/*"},
		{"Effect":"Deny","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::site/secret/*"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path, body, location string
		code                 int
	}{
		{"/", "home", "", 200},
		{"/index.html", "home", "", 200},
		{"/docs/", "docs home", "", 200},
		{"/docs", "", "/docs/", 302},
		{"/old", "", "/docs/", 301},
		{"/missing.png", "not here", "", 404},
		{"/secret/", "not here", "", 403},
		{"/blog/2026/hello", "", "http://blog.example.com/posts/2026/hello", 301},
	}
	for _, c := range cases {
		code, body, h := visit(c.path)
		if code != c.code || (c.body != "" && body != c.body) || h.Get("Location") != c.location {
			t.Errorf("%s: %d %q %q", c.path, code, body, h.Get("Location"))
		}
	}
	// The website endpoint is read-only.
	req, _ := http.NewRequest(http.MethodPut, e.srv.URL+"/x", strings.NewReader("x"))
	req.Host = "site.web.test"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("PUT: %d", resp.StatusCode)
	}
	got, err := e.client.GetBucketWebsite(ctx, &s3.GetBucketWebsiteInput{Bucket: aws.String("site")})
	if err != nil || aws.ToString(got.IndexDocument.Suffix) != "index.html" || len(got.RoutingRules) != 1 {
		t.Fatalf("get website: %+v %v", got, err)
	}
	head, err := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("site"), Key: aws.String("old")})
	if err != nil || aws.ToString(head.WebsiteRedirectLocation) != "/docs/" {
		t.Fatalf("redirect location header: %+v %v", head, err)
	}

	// Redirect everything.
	e.mkBucket("www.example.com")
	_, err = e.client.PutBucketWebsite(ctx, &s3.PutBucketWebsiteInput{Bucket: aws.String("www.example.com"), WebsiteConfiguration: &types.WebsiteConfiguration{
		RedirectAllRequestsTo: &types.RedirectAllRequestsTo{HostName: aws.String("example.com"), Protocol: types.ProtocolHttps}}})
	if err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest(http.MethodGet, e.srv.URL+"/a/b", nil)
	req.Host = "www.example.com"
	req.Header.Set("X-Gio-Website", "1")
	resp, err = noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 301 || resp.Header.Get("Location") != "https://example.com/a/b" {
		t.Fatalf("redirect all: %d %v", resp.StatusCode, resp.Header)
	}
	if _, err := e.client.DeleteBucketWebsite(ctx, &s3.DeleteBucketWebsiteInput{Bucket: aws.String("site")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetBucketWebsite(ctx, &s3.GetBucketWebsiteInput{Bucket: aws.String("site")}); errCode(err) != "NoSuchWebsiteConfiguration" {
		t.Fatalf("after delete: %v", err)
	}
}
