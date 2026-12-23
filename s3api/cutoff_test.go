package s3api_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/gsoultan/gio/engine/enginetest"
	"github.com/gsoultan/gio/engine/erasure"
)

// TestCutUploadKeepsTheOldObject cuts the connection in the middle of a PUT.
// The object must stay as it was, whatever stands between the request and
// the disk.
func TestCutUploadKeepsTheOldObject(t *testing.T) {
	for _, tc := range []struct {
		name    string
		erasure bool
		header  string
	}{
		{"plain", false, ""},
		{"SSE-S3", false, "AES256"},
		{"erasure coded", true, ""},
		{"erasure coded with SSE-S3", true, "AES256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.erasure {
				c := enginetest.NewCluster(3)
				e.h.Engine = &erasure.Engine{T: c, P: c, Data: 2, Parity: 1}
			}
			e.mkBucket("cut")
			e.put("cut", "k", "old")

			req, err := http.NewRequest("PUT", e.srv.URL+"/cut/k", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = 1000
			req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
			if tc.header != "" {
				req.Header.Set("X-Amz-Server-Side-Encryption", tc.header)
			}
			if err := v4.NewSigner().SignHTTP(context.Background(), aws.Credentials{AccessKeyID: testAK, SecretAccessKey: testSK},
				req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now()); err != nil {
				t.Fatal(err)
			}
			conn, err := net.Dial("tcp", req.URL.Host)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(conn, "PUT /cut/k HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000\r\n", req.URL.Host)
			req.Header.Write(conn)
			fmt.Fprintf(conn, "\r\n%s", strings.Repeat("n", 500))
			// Half-close, so the answer can still be read.
			conn.(*net.TCPConn).CloseWrite()
			answer, _ := io.ReadAll(conn)
			conn.Close()
			if strings.HasPrefix(string(answer), "HTTP/1.1 200") {
				t.Errorf("half an upload was accepted")
			}
			if got := e.get("cut", "k"); got != "old" {
				t.Errorf("the object is now %d bytes of the cut upload", len(got))
			}
		})
	}
}
