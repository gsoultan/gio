package s3api

import (
	"encoding/xml"
	"net/http"
	"strconv"
	"strings"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

type corsRuleXML struct {
	ID             string   `xml:"ID,omitempty"`
	AllowedHeaders []string `xml:"AllowedHeader"`
	AllowedMethods []string `xml:"AllowedMethod"`
	AllowedOrigins []string `xml:"AllowedOrigin"`
	ExposeHeaders  []string `xml:"ExposeHeader"`
	MaxAgeSeconds  *int     `xml:"MaxAgeSeconds,omitempty"`
}

type corsXML struct {
	XMLName xml.Name      `xml:"CORSConfiguration"`
	Xmlns   string        `xml:"xmlns,attr,omitempty"`
	Rules   []corsRuleXML `xml:"CORSRule"`
}

var errNoCORS = &s3err.Error{Code: "NoSuchCORSConfiguration", Status: http.StatusNotFound,
	Message: "The CORS configuration does not exist"}

func parseCORS(doc string) (*corsXML, error) {
	var c corsXML
	if err := xml.Unmarshal([]byte(doc), &c); err != nil {
		return nil, s3err.MalformedXML
	}
	return &c, nil
}

func validateCORS(c *corsXML) error {
	if len(c.Rules) == 0 || len(c.Rules) > 100 {
		return s3err.MalformedXML
	}
	for _, r := range c.Rules {
		if len(r.AllowedMethods) == 0 || len(r.AllowedOrigins) == 0 || len(r.ID) > 255 {
			return s3err.MalformedXML
		}
		for _, m := range r.AllowedMethods {
			switch m {
			case http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodHead:
			default:
				return s3err.InvalidRequest.WithMessage("Found unsupported HTTP method in CORS config. Unsupported method is " + m)
			}
		}
		for _, o := range r.AllowedOrigins {
			if strings.Count(o, "*") > 1 {
				return s3err.InvalidRequest.WithMessage("AllowedOrigin \"" + o + "\" can not have more than one wildcard.")
			}
		}
		for _, h := range r.AllowedHeaders {
			if strings.Count(h, "*") > 1 {
				return s3err.InvalidRequest.WithMessage("AllowedHeader \"" + h + "\" can not have more than one wildcard.")
			}
		}
	}
	return nil
}

// wildMatch matches s against a pattern with at most one "*".
func wildMatch(pattern, s string) bool {
	before, after, ok := strings.Cut(pattern, "*")
	if !ok {
		return pattern == s
	}
	return len(s) >= len(before)+len(after) && strings.HasPrefix(s, before) && strings.HasSuffix(s, after)
}

func (r *corsRuleXML) matchOrigin(origin string) (string, bool) {
	for _, o := range r.AllowedOrigins {
		if o == "*" {
			return "*", true
		}
		if wildMatch(strings.ToLower(o), strings.ToLower(origin)) {
			return origin, true
		}
	}
	return "", false
}

func (r *corsRuleXML) allowsMethod(m string) bool {
	for _, x := range r.AllowedMethods {
		if x == m {
			return true
		}
	}
	return false
}

func (r *corsRuleXML) allowsHeader(h string) bool {
	h = strings.ToLower(strings.TrimSpace(h))
	for _, a := range r.AllowedHeaders {
		if wildMatch(strings.ToLower(a), h) {
			return true
		}
	}
	return false
}

// corsMatch finds the first rule for origin and method that allows every
// requested header.
func corsMatch(c *corsXML, origin, method string, headers []string) (*corsRuleXML, string) {
	for i := range c.Rules {
		r := &c.Rules[i]
		allow, ok := r.matchOrigin(origin)
		if !ok || !r.allowsMethod(method) {
			continue
		}
		all := true
		for _, h := range headers {
			if h = strings.TrimSpace(h); h != "" && !r.allowsHeader(h) {
				all = false
				break
			}
		}
		if all {
			return r, allow
		}
	}
	return nil, ""
}

func setCORSHeaders(h http.Header, r *corsRuleXML, allowOrigin string) {
	h.Set("Access-Control-Allow-Origin", allowOrigin)
	h.Set("Access-Control-Allow-Methods", strings.Join(r.AllowedMethods, ", "))
	if allowOrigin != "*" {
		h.Set("Access-Control-Allow-Credentials", "true")
	}
	if len(r.ExposeHeaders) > 0 {
		h.Set("Access-Control-Expose-Headers", strings.Join(r.ExposeHeaders, ", "))
	}
	if r.MaxAgeSeconds != nil {
		h.Set("Access-Control-Max-Age", strconv.Itoa(*r.MaxAgeSeconds))
	}
}

// applyCORS adds CORS headers to the response of a request that carries
// an Origin header, when the bucket's CORS configuration allows it.
func (s *Server) applyCORS(w http.ResponseWriter, r *http.Request, bucket string) {
	origin := r.Header.Get("Origin")
	if origin == "" || bucket == "" {
		return
	}
	if r.Method == http.MethodOptions {
		return // the preflight answer sets its own headers
	}
	w.Header().Add("Vary", "Origin, Access-Control-Request-Headers, Access-Control-Request-Method")
	b, err := s.Meta.GetBucket(bucket)
	if err != nil || b.CORS == "" {
		return
	}
	c, err := parseCORS(b.CORS)
	if err != nil {
		return
	}
	// Like RGW, a request that names the method it is checking for with
	// Access-Control-Request-Method is matched on that method.
	method := r.Header.Get("Access-Control-Request-Method")
	if method == "" {
		method = r.Method
	}
	if rule, allow := corsMatch(c, origin, method, nil); rule != nil {
		setCORSHeaders(w.Header(), rule, allow)
	}
}

var errCORSNotEnabled = &s3err.Error{Code: "AccessForbidden", Status: http.StatusForbidden,
	Message: "CORSResponse: CORS is not enabled for this bucket."}

// preflight answers an OPTIONS request. It is not authenticated.
func (s *Server) preflight(w http.ResponseWriter, req *request) error {
	origin := req.Header.Get("Origin")
	method := req.Header.Get("Access-Control-Request-Method")
	if req.bucket == "" {
		return s3err.MethodNotAllowed
	}
	if origin == "" {
		return s3err.InvalidRequest.WithMessage("Insufficient information. Origin request header needed.")
	}
	if method == "" {
		return s3err.InvalidRequest.WithMessage("Invalid Access-Control-Request-Method: null")
	}
	b, err := s.Meta.GetBucket(req.bucket)
	if err != nil {
		return err
	}
	if b.CORS == "" {
		return errCORSNotEnabled
	}
	c, err := parseCORS(b.CORS)
	if err != nil {
		return err
	}
	var headers []string
	if v := req.Header.Get("Access-Control-Request-Headers"); v != "" {
		headers = strings.Split(v, ",")
	}
	rule, allow := corsMatch(c, origin, method, headers)
	if rule == nil {
		return errCORSNotEnabled.WithMessage("CORSResponse: This CORS request is not allowed. This is usually because the evalution of Origin, request method / Access-Control-Request-Method or Access-Control-Request-Headers are not whitelisted by the resource's CORS spec.")
	}
	h := w.Header()
	setCORSHeaders(h, rule, allow)
	if v := req.Header.Get("Access-Control-Request-Headers"); v != "" {
		h.Set("Access-Control-Allow-Headers", v)
	}
	h.Add("Vary", "Origin, Access-Control-Request-Headers, Access-Control-Request-Method")
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) putBucketCORS(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutBucketCORS); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in corsXML
	if err := readXML(body, &in); err != nil {
		return err
	}
	if err := validateCORS(&in); err != nil {
		return err
	}
	in.Xmlns = xmlns
	doc, err := xml.Marshal(in)
	if err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.CORS = string(doc)
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getBucketCORS(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetBucketCORS)
	if err != nil {
		return err
	}
	if b.CORS == "" {
		return errNoCORS
	}
	c, err := parseCORS(b.CORS)
	if err != nil {
		return err
	}
	c.Xmlns = xmlns
	return writeXML(w, http.StatusOK, c)
}

func (s *Server) deleteBucketCORS(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutBucketCORS); err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.CORS = ""
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
