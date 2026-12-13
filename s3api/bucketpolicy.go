package s3api

import (
	"encoding/xml"
	"errors"
	"io"
	"net/http"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/policy"
	"github.com/gsoultan/gio/s3err"
)

func (s *Server) putBucketPolicy(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutBucketPolicy); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	doc, err := io.ReadAll(io.LimitReader(body, policy.MaxSize+1))
	if err != nil {
		return err
	}
	if _, err := policy.Parse(doc, req.bucket); err != nil {
		var pe *policy.Error
		if errors.As(err, &pe) {
			return s3err.MalformedPolicy.WithMessage(pe.Msg)
		}
		return err
	}
	// Keep the document as sent: GetBucketPolicy returns it unchanged.
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Policy = string(doc)
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) getBucketPolicy(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetBucketPolicy)
	if err != nil {
		return err
	}
	if b.Policy == "" {
		return s3err.NoSuchBucketPolicy
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err = io.WriteString(w, b.Policy)
	return err
}

func (s *Server) deleteBucketPolicy(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actDeleteBucketPolicy); err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Policy = ""
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) getBucketPolicyStatus(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetBucketPolicyStatus)
	if err != nil {
		return err
	}
	if b.Policy == "" {
		return s3err.NoSuchBucketPolicy
	}
	p, err := s.policies.get(b.Name, b.Policy)
	if err != nil {
		return err
	}
	return writeXML(w, http.StatusOK, struct {
		XMLName  xml.Name `xml:"PolicyStatus"`
		Xmlns    string   `xml:"xmlns,attr"`
		IsPublic bool     `xml:"IsPublic"`
	}{Xmlns: xmlns, IsPublic: p.IsPublic()})
}

