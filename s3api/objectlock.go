package s3api

import (
	"encoding/xml"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

// Object Lock: write-once-read-many protection for object versions. A
// version under retention or legal hold cannot be deleted or overwritten
// in place; COMPLIANCE retention cannot be shortened by anyone,
// GOVERNANCE retention only with x-amz-bypass-governance-retention and the
// s3:BypassGovernanceRetention permission.

const (
	hdrLockMode      = "X-Amz-Object-Lock-Mode"
	hdrLockUntil     = "X-Amz-Object-Lock-Retain-Until-Date"
	hdrLockLegalHold = "X-Amz-Object-Lock-Legal-Hold"
	hdrBypass        = "X-Amz-Bypass-Governance-Retention"
)

var (
	errRetentionPeriod = &s3err.Error{Code: "InvalidRetentionPeriod", Status: http.StatusBadRequest, Message: "Default retention period must be a positive integer value."}
	errLockMissing     = s3err.InvalidRequest.WithMessage("Bucket is missing Object Lock Configuration")
	errObjectLocked    = s3err.AccessDenied.WithMessage("Access Denied because object protected by object lock.")
	errLockVersioning  = invalidBucketState.WithMessage("An Object Lock configuration is present on this bucket, so the versioning state cannot be changed.")
	errLockNeedsVersio = invalidBucketState.WithMessage("Versioning must be 'Enabled' on the bucket to apply a Object Lock configuration")
	invalidBucketState = &s3err.Error{Code: "InvalidBucketState", Status: http.StatusConflict, Message: "The request is not valid with the current state of the bucket."}
	noLockConfig       = &s3err.Error{Code: "ObjectLockConfigurationNotFoundError", Status: http.StatusNotFound, Message: "Object Lock configuration does not exist for this bucket"}
	noObjectLock       = &s3err.Error{Code: "NoSuchObjectLockConfiguration", Status: http.StatusNotFound, Message: "The specified object does not have a ObjectLock configuration"}
)

type objectLockXML struct {
	XMLName           xml.Name `xml:"ObjectLockConfiguration"`
	Xmlns             string   `xml:"xmlns,attr,omitempty"`
	ObjectLockEnabled string   `xml:"ObjectLockEnabled,omitempty"`
	Rule              *struct {
		DefaultRetention *struct {
			Mode  string `xml:"Mode,omitempty"`
			Days  int    `xml:"Days,omitempty"`
			Years int    `xml:"Years,omitempty"`
		} `xml:"DefaultRetention"`
	} `xml:"Rule,omitempty"`
}

type retentionXML struct {
	XMLName         xml.Name `xml:"Retention"`
	Xmlns           string   `xml:"xmlns,attr,omitempty"`
	Mode            string   `xml:"Mode,omitempty"`
	RetainUntilDate string   `xml:"RetainUntilDate,omitempty"`
}

type legalHoldXML struct {
	XMLName xml.Name `xml:"LegalHold"`
	Xmlns   string   `xml:"xmlns,attr,omitempty"`
	Status  string   `xml:"Status"`
}

func validLockMode(m string) bool { return m == meta.LockGovernance || m == meta.LockCompliance }

func parseLockDate(v string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return t, s3err.InvalidArgument.WithMessage("The retain until date is not a valid ISO 8601 date.")
	}
	return t.UTC(), nil
}

// lockFor works out the retention of a new version from the request's
// Object Lock headers or the bucket default. It checks the permissions
// the headers need.
func (s *Server) lockFor(req *request, b meta.Bucket, key string) (meta.Retention, error) {
	var r meta.Retention
	mode, until, hold := req.Header.Get(hdrLockMode), req.Header.Get(hdrLockUntil), req.Header.Get(hdrLockLegalHold)
	if b.ObjectLock == nil {
		if mode != "" || until != "" || hold != "" {
			return r, errLockMissing
		}
		return r, nil
	}
	switch {
	case mode == "" && until == "":
		if d := b.ObjectLock; d.Mode != "" {
			r.Mode = d.Mode
			r.Until = s.now().AddDate(d.Years, 0, d.Days)
		}
	case mode == "" || until == "":
		return r, s3err.InvalidArgument.WithMessage("x-amz-object-lock-retain-until-date and x-amz-object-lock-mode must both be supplied")
	default:
		if !validLockMode(mode) {
			return r, s3err.InvalidArgument.WithMessage("Unknown wormMode directive.")
		}
		t, err := parseLockDate(until)
		if err != nil {
			return r, err
		}
		if !t.After(s.now()) {
			return r, s3err.InvalidArgument.WithMessage("The retain until date must be in the future!")
		}
		if err := s.allowed(req, b, key, actPutObjectRetention); err != nil {
			return r, err
		}
		r.Mode, r.Until = mode, t
	}
	switch hold {
	case "":
	case "ON", "OFF":
		if err := s.allowed(req, b, key, actPutObjectLegalHold); err != nil {
			return r, err
		}
		r.LegalHold = hold == "ON"
	default:
		return r, s3err.InvalidArgument.WithMessage("Legal Hold must be either of 'ON' or 'OFF'")
	}
	return r, nil
}

func lockHeaders(w http.ResponseWriter, r meta.Retention) {
	if r.Mode != "" {
		w.Header().Set(hdrLockMode, r.Mode)
		w.Header().Set(hdrLockUntil, r.Until.UTC().Format(time.RFC3339))
	}
	if r.LegalHold {
		w.Header().Set(hdrLockLegalHold, "ON")
	}
}

// bypassGovernance reports whether the request asks to bypass governance
// retention and may.
func (s *Server) bypassGovernance(req *request, b meta.Bucket, key string) bool {
	return strings.EqualFold(req.Header.Get(hdrBypass), "true") && s.allowed(req, b, key, actBypassGovernance) == nil
}

// deleteGuard refuses to remove a version that Object Lock protects.
func (s *Server) deleteGuard(bypass bool) func(*meta.Object) error {
	return func(o *meta.Object) error {
		if o.Lock.Locked(s.now(), bypass) {
			return errObjectLocked
		}
		return nil
	}
}

func (s *Server) putObjectLockConfiguration(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutBucketObjectLock); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in objectLockXML
	if err := readXML(body, &in); err != nil {
		return err
	}
	if in.ObjectLockEnabled != "Enabled" {
		return s3err.MalformedXML
	}
	cfg := &meta.ObjectLock{}
	if in.Rule != nil {
		d := in.Rule.DefaultRetention
		if d == nil || !validLockMode(d.Mode) {
			return s3err.MalformedXML
		}
		if d.Days != 0 && d.Years != 0 {
			return s3err.MalformedXML.WithMessage("Default retention needs either Days or Years, not both.")
		}
		if d.Days < 0 || d.Years < 0 || d.Days+d.Years == 0 || d.Days > 36500 || d.Years > 100 {
			return errRetentionPeriod
		}
		cfg.Mode, cfg.Days, cfg.Years = d.Mode, d.Days, d.Years
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		if b.Versioning != meta.VersioningEnabled {
			return errLockNeedsVersio
		}
		b.ObjectLock = cfg
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getObjectLockConfiguration(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetBucketObjectLock)
	if err != nil {
		return err
	}
	if b.ObjectLock == nil {
		return noLockConfig
	}
	out := objectLockXML{Xmlns: xmlns, ObjectLockEnabled: "Enabled"}
	if l := b.ObjectLock; l.Mode != "" {
		out.Rule = &struct {
			DefaultRetention *struct {
				Mode  string `xml:"Mode,omitempty"`
				Days  int    `xml:"Days,omitempty"`
				Years int    `xml:"Years,omitempty"`
			} `xml:"DefaultRetention"`
		}{}
		out.Rule.DefaultRetention = &struct {
			Mode  string `xml:"Mode,omitempty"`
			Days  int    `xml:"Days,omitempty"`
			Years int    `xml:"Years,omitempty"`
		}{l.Mode, l.Days, l.Years}
	}
	return writeXML(w, http.StatusOK, out)
}

// lockedBucket loads a bucket for a retention or legal hold call.
func (s *Server) lockedBucket(req *request, action string) (meta.Bucket, error) {
	b, err := s.bucketFor(req, req.bucket, req.key, action)
	if err != nil {
		return b, err
	}
	if b.ObjectLock == nil {
		return b, errLockMissing
	}
	return b, nil
}

func versionErr(err error, vid string) error {
	var dm *meta.DeleteMarkerError
	switch {
	case errors.As(err, &dm):
		return s3err.MethodNotAllowed
	case errors.Is(err, meta.ErrObjectNotFound) && vid != "":
		return s3err.NoSuchVersion
	case errors.Is(err, meta.ErrObjectNotFound):
		return s3err.NoSuchKey
	}
	return err
}

func (s *Server) putObjectRetention(w http.ResponseWriter, req *request) error {
	b, err := s.lockedBucket(req, actPutObjectRetention)
	if err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in retentionXML
	if err := readXML(body, &in); err != nil {
		return err
	}
	var want meta.Retention
	switch {
	case in.Mode == "" && in.RetainUntilDate == "":
	case in.Mode == "" || in.RetainUntilDate == "" || !validLockMode(in.Mode):
		return s3err.MalformedXML
	default:
		t, err := parseLockDate(in.RetainUntilDate)
		if err != nil {
			return err
		}
		if !t.After(s.now()) {
			return s3err.InvalidArgument.WithMessage("The retain until date must be in the future!")
		}
		want.Mode, want.Until = in.Mode, t
	}
	bypass := s.bypassGovernance(req, b, req.key)
	vid := req.query.Get("versionId")
	err = s.Meta.UpdateObject(req.bucket, req.key, vid, func(o *meta.Object) error {
		cur := o.Lock
		if cur.Mode != "" && s.now().Before(cur.Until) {
			// Extending in the same mode is always allowed. Anything else,
			// including a change of mode, needs a governance lock and
			// bypass.
			stronger := want.Mode == cur.Mode && !want.Until.Before(cur.Until)
			if !stronger && (cur.Mode == meta.LockCompliance || !bypass) {
				return errObjectLocked
			}
		}
		o.Lock.Mode, o.Lock.Until = want.Mode, want.Until
		return nil
	})
	if err != nil {
		return versionErr(err, vid)
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getObjectRetention(w http.ResponseWriter, req *request) error {
	if _, err := s.lockedBucket(req, actGetObjectRetention); err != nil {
		return err
	}
	vid := req.query.Get("versionId")
	o, err := s.Meta.GetObject(req.bucket, req.key, vid)
	if err != nil {
		return versionErr(err, vid)
	}
	if o.Lock.Mode == "" {
		return noObjectLock
	}
	return writeXML(w, http.StatusOK, retentionXML{Xmlns: xmlns, Mode: o.Lock.Mode,
		RetainUntilDate: o.Lock.Until.UTC().Format(time.RFC3339Nano)})
}

func (s *Server) putObjectLegalHold(w http.ResponseWriter, req *request) error {
	if _, err := s.lockedBucket(req, actPutObjectLegalHold); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in legalHoldXML
	if err := readXML(body, &in); err != nil {
		return err
	}
	if in.Status != "ON" && in.Status != "OFF" {
		return s3err.MalformedXML
	}
	vid := req.query.Get("versionId")
	err = s.Meta.UpdateObject(req.bucket, req.key, vid, func(o *meta.Object) error {
		o.Lock.LegalHold = in.Status == "ON"
		return nil
	})
	if err != nil {
		return versionErr(err, vid)
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getObjectLegalHold(w http.ResponseWriter, req *request) error {
	if _, err := s.lockedBucket(req, actGetObjectLegalHold); err != nil {
		return err
	}
	vid := req.query.Get("versionId")
	o, err := s.Meta.GetObject(req.bucket, req.key, vid)
	if err != nil {
		return versionErr(err, vid)
	}
	status := "OFF"
	if o.Lock.LegalHold {
		status = "ON"
	}
	return writeXML(w, http.StatusOK, legalHoldXML{Xmlns: xmlns, Status: status})
}
