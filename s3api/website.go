package s3api

import (
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

// WebsiteHeader marks a request for the static website endpoint. The
// website listener sets it; the website is anonymous and read-only, so a
// client setting it gains nothing.
const WebsiteHeader = "X-Gio-Website"

type redirectXML struct {
	HostName             string `xml:"HostName,omitempty"`
	HTTPRedirectCode     string `xml:"HttpRedirectCode,omitempty"`
	Protocol             string `xml:"Protocol,omitempty"`
	ReplaceKeyPrefixWith string `xml:"ReplaceKeyPrefixWith,omitempty"`
	ReplaceKeyWith       string `xml:"ReplaceKeyWith,omitempty"`
}

type routingRuleXML struct {
	Condition *struct {
		HTTPErrorCodeReturnedEquals string `xml:"HttpErrorCodeReturnedEquals,omitempty"`
		KeyPrefixEquals             string `xml:"KeyPrefixEquals,omitempty"`
	} `xml:"Condition,omitempty"`
	Redirect redirectXML `xml:"Redirect"`
}

type websiteXML struct {
	XMLName       xml.Name `xml:"WebsiteConfiguration"`
	Xmlns         string   `xml:"xmlns,attr,omitempty"`
	ErrorDocument *struct {
		Key string `xml:"Key"`
	} `xml:"ErrorDocument,omitempty"`
	IndexDocument *struct {
		Suffix string `xml:"Suffix"`
	} `xml:"IndexDocument,omitempty"`
	RedirectAllRequestsTo *struct {
		HostName string `xml:"HostName"`
		Protocol string `xml:"Protocol,omitempty"`
	} `xml:"RedirectAllRequestsTo,omitempty"`
	RoutingRules []routingRuleXML `xml:"RoutingRules>RoutingRule"`
}

var errNoWebsite = &s3err.Error{Code: "NoSuchWebsiteConfiguration", Status: http.StatusNotFound,
	Message: "The specified bucket does not have a website configuration"}

func validateWebsite(c *websiteXML) error {
	bad := func(msg string) error { return s3err.InvalidArgument.WithMessage(msg) }
	if c.RedirectAllRequestsTo != nil {
		if c.IndexDocument != nil || c.ErrorDocument != nil || len(c.RoutingRules) > 0 {
			return bad("RedirectAllRequestsTo cannot be provided in conjunction with other Routing Rules.")
		}
		if c.RedirectAllRequestsTo.HostName == "" {
			return bad("A host name must be provided.")
		}
		if p := c.RedirectAllRequestsTo.Protocol; p != "" && p != "http" && p != "https" {
			return bad("Invalid protocol, protocol can be http or https. If not defined the protocol will be selected automatically.")
		}
		return nil
	}
	if c.IndexDocument == nil || c.IndexDocument.Suffix == "" {
		return bad("A value for IndexDocument Suffix must be provided if RedirectAllRequestsTo is empty")
	}
	if strings.Contains(c.IndexDocument.Suffix, "/") {
		return bad("The IndexDocument Suffix is not well formed")
	}
	if c.ErrorDocument != nil && c.ErrorDocument.Key == "" {
		return bad("The ErrorDocument Key is not well formed")
	}
	if len(c.RoutingRules) > 50 {
		return bad("The number of routing rules must not exceed 50.")
	}
	for _, r := range c.RoutingRules {
		rd := r.Redirect
		if rd.ReplaceKeyPrefixWith != "" && rd.ReplaceKeyWith != "" {
			return bad("You can only define ReplaceKeyPrefix or ReplaceKey but not both.")
		}
		if p := rd.Protocol; p != "" && p != "http" && p != "https" {
			return bad("Invalid protocol, protocol can be http or https.")
		}
		if c := rd.HTTPRedirectCode; c != "" {
			n, err := strconv.Atoi(c)
			if err != nil || n < 300 || n > 399 || n == 300 {
				return bad("The provided HTTP redirect code (" + c + ") is not valid. Valid codes are 3XX except 300.")
			}
		}
		if r.Condition != nil {
			if c := r.Condition.HTTPErrorCodeReturnedEquals; c != "" {
				n, err := strconv.Atoi(c)
				if err != nil || n < 400 || n > 599 {
					return bad("The provided HTTP error code (" + c + ") is not valid. Valid codes are 4XX or 5XX.")
				}
			}
		}
	}
	return nil
}

func (s *Server) putBucketWebsite(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutBucketWebsite); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in websiteXML
	if err := readXML(body, &in); err != nil {
		return err
	}
	if err := validateWebsite(&in); err != nil {
		return err
	}
	in.Xmlns = xmlns
	doc, err := xml.Marshal(in)
	if err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Website = string(doc)
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getBucketWebsite(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetBucketWebsite)
	if err != nil {
		return err
	}
	if b.Website == "" {
		return errNoWebsite
	}
	var c websiteXML
	if err := xml.Unmarshal([]byte(b.Website), &c); err != nil {
		return err
	}
	c.Xmlns = xmlns
	return writeXML(w, http.StatusOK, c)
}

func (s *Server) deleteBucketWebsite(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actDeleteBucketWebsite); err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Website = ""
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// isWebsite reports whether r is for the static website endpoint.
func (s *Server) isWebsite(r *http.Request) bool {
	if r.Header.Get(WebsiteHeader) == "1" {
		return true
	}
	host := hostOnly(r.Host)
	for _, d := range s.WebsiteDomains {
		if strings.HasSuffix(host, "."+strings.ToLower(d)) {
			return true
		}
	}
	return false
}

func hostOnly(h string) string {
	if x, _, err := net.SplitHostPort(h); err == nil {
		h = x
	}
	return strings.ToLower(h)
}

// websiteBucket picks the bucket from the Host header: <bucket>.<website
// domain>, or the whole host name for a bucket named after a domain that
// points at gio with a CNAME record.
func (s *Server) websiteBucket(r *http.Request) string {
	host := hostOnly(r.Host)
	for _, d := range s.WebsiteDomains {
		if b, ok := strings.CutSuffix(host, "."+strings.ToLower(d)); ok {
			return b
		}
	}
	return host
}

// WebsiteHandler serves buckets as static websites on their own listener.
// The bucket is taken from the Host header.
func (s *Server) WebsiteHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(WebsiteHeader, "1")
		s.ServeHTTP(w, r)
	})
}

// websiteError is an error page the website endpoint answers with.
type websiteError struct {
	status int
	code   string
	msg    string
}

// serveWebsite answers a website endpoint request: anonymous GET and HEAD
// with index documents, redirects and error documents, as S3 does.
func (s *Server) serveWebsite(w http.ResponseWriter, r *http.Request) {
	reqID := newRequestID()
	w.Header().Set("X-Amz-Request-Id", reqID)
	w.Header().Set("Server", "gio")
	bucket := s.websiteBucket(r)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.websitePage(w, r, websiteError{http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource."}, reqID)
		return
	}
	b, err := s.Meta.GetBucket(bucket)
	if err != nil {
		s.websitePage(w, r, websiteError{http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist"}, reqID)
		return
	}
	if b.Website == "" {
		s.websitePage(w, r, websiteError{http.StatusNotFound, "NoSuchWebsiteConfiguration", "The specified bucket does not have a website configuration"}, reqID)
		return
	}
	var cfg websiteXML
	if err := xml.Unmarshal([]byte(b.Website), &cfg); err != nil {
		s.websitePage(w, r, websiteError{http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again."}, reqID)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	if ra := cfg.RedirectAllRequestsTo; ra != nil {
		proto := ra.Protocol
		if proto == "" {
			proto = "http"
			if r.TLS != nil {
				proto = "https"
			}
		}
		http.Redirect(w, r, proto+"://"+ra.HostName+"/"+key, http.StatusMovedPermanently)
		return
	}
	// Routing rules without an error-code condition apply before the
	// object is looked up.
	for _, rule := range cfg.RoutingRules {
		if rule.Condition != nil && rule.Condition.HTTPErrorCodeReturnedEquals != "" {
			continue
		}
		if rule.Condition == nil || strings.HasPrefix(key, rule.Condition.KeyPrefixEquals) {
			s.websiteRedirect(w, r, rule, key)
			return
		}
	}
	suffix := cfg.IndexDocument.Suffix
	lookup := key
	if lookup == "" || strings.HasSuffix(lookup, "/") {
		lookup += suffix
	}
	anon := &request{Request: r, id: reqID, bucket: bucket, key: lookup, query: url.Values{},
		auth: &auth.Result{Anonymous: true}}
	werr := s.websiteObject(w, anon, b)
	if werr == nil {
		return
	}
	if werr.status == http.StatusNotFound && !strings.HasSuffix(key, "/") && key != "" {
		// A "folder" with an index document: redirect to its slash form.
		if _, err := s.Meta.GetObject(bucket, key+"/"+suffix, ""); err == nil {
			http.Redirect(w, r, "/"+key+"/", http.StatusFound)
			return
		}
	}
	for _, rule := range cfg.RoutingRules {
		c := rule.Condition
		if c == nil || c.HTTPErrorCodeReturnedEquals != strconv.Itoa(werr.status) {
			continue
		}
		if strings.HasPrefix(key, c.KeyPrefixEquals) {
			s.websiteRedirect(w, r, rule, key)
			return
		}
	}
	if cfg.ErrorDocument != nil && werr.status < 500 {
		edoc := &request{Request: r, id: reqID, bucket: bucket, key: cfg.ErrorDocument.Key, query: url.Values{},
			auth: &auth.Result{Anonymous: true}}
		if s.websiteDocument(w, edoc, b, werr.status) {
			return
		}
	}
	s.websitePage(w, r, *werr, reqID)
}

// websiteObject serves one object to an anonymous website visitor.
func (s *Server) websiteObject(w http.ResponseWriter, req *request, b meta.Bucket) *websiteError {
	if err := s.allowed(req, b, req.key, actGetObject); err != nil {
		return &websiteError{http.StatusForbidden, "AccessDenied", "Access Denied"}
	}
	o, err := s.Meta.GetObject(req.bucket, req.key, "")
	if err != nil {
		if errors.Is(err, meta.ErrObjectNotFound) {
			return &websiteError{http.StatusNotFound, "NoSuchKey", "The specified key does not exist."}
		}
		return &websiteError{http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again."}
	}
	if loc := o.Headers[hdrWebsiteRedirect]; loc != "" {
		http.Redirect(w, req.Request, loc, http.StatusMovedPermanently)
		return nil
	}
	if o.SSE != nil && o.SSE.Algorithm == sseC {
		return &websiteError{http.StatusForbidden, "AccessDenied", "Access Denied"}
	}
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	if err := s.getObject(rec, req, req.Method == http.MethodHead); err != nil {
		se, _ := toS3Error(err)
		if se.Status == http.StatusNotModified || se.Status == http.StatusPreconditionFailed || se.Status == http.StatusRequestedRangeNotSatisfiable {
			s.writeError(rec, req, err)
			return nil
		}
		return &websiteError{se.Status, se.Code, se.Message}
	}
	return nil
}

// websiteDocument serves the error document with status. It reports false
// when the document cannot be read, so the default page is used.
func (s *Server) websiteDocument(w http.ResponseWriter, req *request, b meta.Bucket, status int) bool {
	if s.allowed(req, b, req.key, actGetObject) != nil {
		return false
	}
	o, err := s.Meta.GetObject(req.bucket, req.key, "")
	if err != nil || o.SSE != nil && o.SSE.Algorithm == sseC {
		return false
	}
	dataKey, err := s.dataKey(req, o.SSE, req.bucket, req.key, ownPrefix)
	if err != nil {
		return false
	}
	setObjectHeaders(w, o)
	w.Header().Set("Content-Length", strconv.FormatInt(o.Size, 10))
	w.WriteHeader(status)
	if req.Method == http.MethodHead || o.Size == 0 {
		return true
	}
	rc := s.objectReader(req.Context(), o, 0, o.Size-1, dataKey)
	defer rc.Close()
	io.Copy(w, rc)
	return true
}

func (s *Server) websiteRedirect(w http.ResponseWriter, r *http.Request, rule routingRuleXML, key string) {
	rd := rule.Redirect
	proto := rd.Protocol
	if proto == "" {
		proto = "http"
		if r.TLS != nil {
			proto = "https"
		}
	}
	host := rd.HostName
	if host == "" {
		host = r.Host
	}
	switch {
	case rd.ReplaceKeyWith != "":
		key = rd.ReplaceKeyWith
	case rd.ReplaceKeyPrefixWith != "" || rule.Condition != nil && rule.Condition.KeyPrefixEquals != "":
		prefix := ""
		if rule.Condition != nil {
			prefix = rule.Condition.KeyPrefixEquals
		}
		key = rd.ReplaceKeyPrefixWith + strings.TrimPrefix(key, prefix)
	}
	code := http.StatusMovedPermanently
	if rd.HTTPRedirectCode != "" {
		code, _ = strconv.Atoi(rd.HTTPRedirectCode)
	}
	http.Redirect(w, r, proto+"://"+host+"/"+key, code)
}

// websitePage writes S3's plain HTML error page.
func (s *Server) websitePage(w http.ResponseWriter, r *http.Request, e websiteError, reqID string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(e.status)
	if r.Method == http.MethodHead {
		return
	}
	fmt.Fprintf(w, "<html>\n<head><title>%d %s</title></head>\n<body>\n<h1>%d %s</h1>\n<ul>\n<li>Code: %s</li>\n<li>Message: %s</li>\n<li>RequestId: %s</li>\n</ul>\n<hr/>\n</body>\n</html>\n",
		e.status, http.StatusText(e.status), e.status, http.StatusText(e.status),
		html.EscapeString(e.code), html.EscapeString(e.msg), reqID)
}
