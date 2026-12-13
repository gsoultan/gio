package s3api

import (
	"encoding/xml"
	"errors"
	"net/http"
	"strings"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

// ACL permissions.
const (
	permRead        = "READ"
	permWrite       = "WRITE"
	permReadACP     = "READ_ACP"
	permWriteACP    = "WRITE_ACP"
	permFullControl = "FULL_CONTROL"
)

// Grantee types and the predefined groups.
const (
	granteeUser  = "CanonicalUser"
	granteeGroup = "Group"
	granteeEmail = "AmazonCustomerByEmail"

	groupAllUsers  = "http://acs.amazonaws.com/groups/global/AllUsers"
	groupAuthUsers = "http://acs.amazonaws.com/groups/global/AuthenticatedUsers"
	groupLogs      = "http://acs.amazonaws.com/groups/s3/LogDelivery"

	xsiNS = "http://www.w3.org/2001/XMLSchema-instance"
)

// Object ownership settings.
const (
	ownershipEnforced  = "BucketOwnerEnforced"
	ownershipPreferred = "BucketOwnerPreferred"
	ownershipWriter    = "ObjectWriter"
)

const (
	actGetBucketAcl         = "s3:GetBucketAcl"
	actPutBucketAcl         = "s3:PutBucketAcl"
	actGetObjectAcl         = "s3:GetObjectAcl"
	actGetObjectVersionAcl  = "s3:GetObjectVersionAcl"
	actPutObjectAcl         = "s3:PutObjectAcl"
	actPutObjectVersionAcl  = "s3:PutObjectVersionAcl"
	actGetOwnershipControls = "s3:GetBucketOwnershipControls"
	actPutOwnershipControls = "s3:PutBucketOwnershipControls"
	actGetBucketCORS        = "s3:GetBucketCORS"
	actPutBucketCORS        = "s3:PutBucketCORS"
	actGetBucketWebsite     = "s3:GetBucketWebsite"
	actPutBucketWebsite     = "s3:PutBucketWebsite"
	actDeleteBucketWebsite  = "s3:DeleteBucketWebsite"
	actRestoreObject        = "s3:RestoreObject"
)

var (
	errACLNotSupported = &s3err.Error{Code: "AccessControlListNotSupported", Status: http.StatusBadRequest,
		Message: "The bucket does not allow ACLs"}
	errNoOwnershipControls = &s3err.Error{Code: "OwnershipControlsNotFoundError", Status: http.StatusNotFound,
		Message: "The bucket ownership controls were not found"}
	errEmailGrant = &s3err.Error{Code: "UnresolvableGrantByEmailAddress", Status: http.StatusBadRequest,
		Message: "The e-mail address you provided does not match any account on record."}
)

// bucketPerms maps a bucket ACL permission to the actions it allows.
var bucketPerms = map[string][]string{
	permRead: {actListBucket, actListBucketVersions, actListBucketMultipart},
	permWrite: {actPutObject, actDeleteObject, actDeleteObjectVersion, actAbortMultipartUpload,
		actListMultipartUploadParts},
	permReadACP:  {actGetBucketAcl},
	permWriteACP: {actPutBucketAcl},
}

// objectPerms maps an object ACL permission to the actions it allows.
var objectPerms = map[string][]string{
	permRead:     {actGetObject, actGetObjectVersion},
	permReadACP:  {actGetObjectAcl, actGetObjectVersionAcl},
	permWriteACP: {actPutObjectAcl, actPutObjectVersionAcl},
}

func permAllows(perms map[string][]string, perm, action string) bool {
	if perm == permFullControl {
		for _, acts := range perms {
			for _, a := range acts {
				if a == action {
					return true
				}
			}
		}
		return false
	}
	for _, a := range perms[perm] {
		if a == action {
			return true
		}
	}
	return false
}

// isObjectACLAction reports whether an object's own ACL can grant action.
func isObjectACLAction(action string) bool { return permAllows(objectPerms, permFullControl, action) }

// grantMatches reports whether g names the caller.
func grantMatches(req *request, g meta.Grant) bool {
	switch g.Type {
	case granteeGroup:
		switch g.URI {
		case groupAllUsers:
			return true
		case groupAuthUsers:
			return !req.auth.Anonymous
		}
		return false
	case granteeUser:
		if req.auth.Anonymous || req.auth.Creds.Session != nil {
			// A role session acts through its policies, not ACL grants.
			return false
		}
		c := req.auth.Creds
		return g.ID == c.Owner || g.ID == c.AccessKey
	}
	return false
}

// aclAllows checks the bucket ACL, and for object actions the object's ACL,
// for a grant that allows action.
func (s *Server) aclAllows(req *request, b meta.Bucket, key, action string) bool {
	if b.Ownership == ownershipEnforced {
		return false
	}
	for _, g := range b.ACL {
		if permAllows(bucketPerms, g.Permission, action) && grantMatches(req, g) {
			return true
		}
	}
	if key == "" || !isObjectACLAction(action) {
		return false
	}
	o, err := s.Meta.GetObject(b.Name, key, req.query.Get("versionId"))
	if err != nil {
		return false
	}
	for _, g := range o.ACL {
		if permAllows(objectPerms, g.Permission, action) && grantMatches(req, g) {
			return true
		}
	}
	return false
}

// cannedACL expands an x-amz-acl value into grants for a resource owned
// by owner.
func cannedACL(name, owner string) ([]meta.Grant, error) {
	own := meta.Grant{Type: granteeUser, ID: owner, Permission: permFullControl}
	group := func(uri, perm string) meta.Grant { return meta.Grant{Type: granteeGroup, URI: uri, Permission: perm} }
	// Group grants come first and the owner's last, as RGW and the
	// conformance suite list them.
	switch name {
	case "private", "bucket-owner-full-control", "bucket-owner-read", "aws-exec-read":
		return []meta.Grant{own}, nil
	case "public-read":
		return []meta.Grant{group(groupAllUsers, permRead), own}, nil
	case "public-read-write":
		return []meta.Grant{group(groupAllUsers, permRead), group(groupAllUsers, permWrite), own}, nil
	case "authenticated-read":
		return []meta.Grant{group(groupAuthUsers, permRead), own}, nil
	case "log-delivery-write":
		return []meta.Grant{group(groupLogs, permWrite), group(groupLogs, permReadACP), own}, nil
	}
	return nil, s3err.InvalidArgument.WithMessage("Invalid canned ACL " + name)
}

var grantHeaders = map[string]string{
	"X-Amz-Grant-Read":         permRead,
	"X-Amz-Grant-Write":        permWrite,
	"X-Amz-Grant-Read-Acp":     permReadACP,
	"X-Amz-Grant-Write-Acp":    permWriteACP,
	"X-Amz-Grant-Full-Control": permFullControl,
}

// parseGrantee parses one grantee of an x-amz-grant-* header, such as
// id="acct" or uri="http://acs.amazonaws.com/groups/global/AllUsers".
func parseGrantee(v, perm string) (meta.Grant, error) {
	k, val, ok := strings.Cut(strings.TrimSpace(v), "=")
	if !ok {
		return meta.Grant{}, s3err.InvalidArgument.WithMessage("Invalid grantee " + v)
	}
	val = strings.Trim(strings.TrimSpace(val), `"`)
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "id":
		return meta.Grant{Type: granteeUser, ID: val, Permission: perm}, nil
	case "uri":
		return meta.Grant{Type: granteeGroup, URI: val, Permission: perm}, nil
	case "emailaddress":
		return meta.Grant{Type: granteeEmail, Email: val, Permission: perm}, nil
	}
	return meta.Grant{}, s3err.InvalidArgument.WithMessage("Invalid grantee " + v)
}

// headerACL reads x-amz-acl or x-amz-grant-* headers. It returns nil
// grants when the request sets neither.
func headerACL(h http.Header, owner string) ([]meta.Grant, bool, error) {
	canned := h.Get("X-Amz-Acl")
	var grants []meta.Grant
	explicit := false
	for name, perm := range grantHeaders {
		v := h.Get(name)
		if v == "" {
			continue
		}
		explicit = true
		for _, part := range strings.Split(v, ",") {
			g, err := parseGrantee(part, perm)
			if err != nil {
				return nil, true, err
			}
			grants = append(grants, g)
		}
	}
	switch {
	case canned != "" && explicit:
		return nil, true, s3err.InvalidRequest.WithMessage("Specifying both Canned ACLs and Header Grants is not allowed")
	case canned != "":
		g, err := cannedACL(canned, owner)
		return g, true, err
	case explicit:
		sortGrants(grants)
		return grants, true, validateGrants(grants)
	}
	return nil, false, nil
}

func sortGrants(g []meta.Grant) {
	order := map[string]int{permFullControl: 0, permWrite: 1, permWriteACP: 2, permRead: 3, permReadACP: 4}
	for i := 1; i < len(g); i++ {
		for j := i; j > 0 && order[g[j].Permission] < order[g[j-1].Permission]; j-- {
			g[j], g[j-1] = g[j-1], g[j]
		}
	}
}

func validateGrants(grants []meta.Grant) error {
	for _, g := range grants {
		switch g.Permission {
		case permRead, permWrite, permReadACP, permWriteACP, permFullControl:
		default:
			return s3err.MalformedACLError
		}
		switch g.Type {
		case granteeUser:
			if g.ID == "" {
				return s3err.InvalidArgument.WithMessage("Invalid id")
			}
		case granteeGroup:
			switch g.URI {
			case groupAllUsers, groupAuthUsers, groupLogs:
			default:
				return s3err.InvalidArgument.WithMessage("Invalid group uri")
			}
		case granteeEmail:
			// gio accounts have no e-mail addresses.
			return errEmailGrant
		default:
			return s3err.MalformedACLError
		}
	}
	return nil
}

// ownerOnlyACL reports whether grants give nobody but owner any access,
// which is all a bucket with ACLs disabled accepts.
func ownerOnlyACL(grants []meta.Grant, owner string) bool {
	for _, g := range grants {
		if g.Type != granteeUser || g.ID != owner || g.Permission != permFullControl {
			return false
		}
	}
	return true
}

// newObjectACL reads the ACL headers of an object write.
func newObjectACL(req *request, b meta.Bucket) ([]meta.Grant, error) {
	grants, set, err := headerACL(req.Header, b.Owner)
	if err != nil || !set {
		return nil, err
	}
	if b.Ownership == ownershipEnforced {
		if !ownerOnlyACL(grants, b.Owner) {
			return nil, errACLNotSupported
		}
		return nil, nil
	}
	return grants, nil
}

type granteeXML struct {
	XMLNSXsi     string `xml:"xmlns:xsi,attr,omitempty"`
	Type         string `xml:"xsi:type,attr,omitempty"`
	ParsedType   string `xml:"http://www.w3.org/2001/XMLSchema-instance type,attr,omitempty"`
	ID           string `xml:"ID,omitempty"`
	DisplayName  string `xml:"DisplayName,omitempty"`
	URI          string `xml:"URI,omitempty"`
	EmailAddress string `xml:"EmailAddress,omitempty"`
}

type grantXML struct {
	Grantee    granteeXML `xml:"Grantee"`
	Permission string     `xml:"Permission"`
}

type aclXML struct {
	XMLName xml.Name   `xml:"AccessControlPolicy"`
	Xmlns   string     `xml:"xmlns,attr,omitempty"`
	Owner   *owner     `xml:"Owner"`
	Grants  []grantXML `xml:"AccessControlList>Grant"`
}

func grantsXML(grants []meta.Grant, ownerID string) []grantXML {
	if grants == nil {
		grants = []meta.Grant{{Type: granteeUser, ID: ownerID, Permission: permFullControl}}
	}
	// Groups first, then accounts, as RGW lists them; the order of a
	// stored ACL carries no meaning.
	ordered := make([]meta.Grant, 0, len(grants))
	for _, g := range grants {
		if g.Type == granteeGroup {
			ordered = append(ordered, g)
		}
	}
	for _, g := range grants {
		if g.Type != granteeGroup {
			ordered = append(ordered, g)
		}
	}
	out := make([]grantXML, 0, len(grants))
	for _, g := range ordered {
		gx := granteeXML{XMLNSXsi: xsiNS, Type: g.Type, URI: g.URI, EmailAddress: g.Email}
		if g.Type == granteeUser {
			gx.ID, gx.DisplayName = g.ID, g.ID
		}
		out = append(out, grantXML{Grantee: gx, Permission: g.Permission})
	}
	return out
}

// bodyACL reads an AccessControlPolicy document.
func bodyACL(req *request) ([]meta.Grant, error) {
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return nil, err
	}
	var in aclXML
	if err := readXML(body, &in); err != nil {
		return nil, s3err.MalformedACLError
	}
	grants := []meta.Grant{}
	for _, g := range in.Grants {
		t := g.Grantee.ParsedType
		if t == "" {
			switch {
			case g.Grantee.URI != "":
				t = granteeGroup
			case g.Grantee.EmailAddress != "":
				t = granteeEmail
			default:
				t = granteeUser
			}
		}
		grants = append(grants, meta.Grant{Type: t, ID: g.Grantee.ID, URI: g.Grantee.URI,
			Email: g.Grantee.EmailAddress, Permission: g.Permission})
	}
	return grants, validateGrants(grants)
}

// requestACL reads a PutBucketAcl or PutObjectAcl request: canned or
// grant headers, or an XML body, but not both.
func requestACL(req *request, owner string) ([]meta.Grant, error) {
	grants, set, err := headerACL(req.Header, owner)
	if err != nil {
		return nil, err
	}
	if set {
		if req.auth.ContentLength > 0 {
			return nil, s3err.UnexpectedContent.WithMessage("This request does not support content")
		}
		return grants, nil
	}
	if req.auth.ContentLength == 0 {
		return nil, s3err.MissingSecurityHeader.WithMessage("Your request was missing a required header: x-amz-acl")
	}
	return bodyACL(req)
}

// getACL answers GetBucketAcl and GetObjectAcl.
func (s *Server) getACL(w http.ResponseWriter, req *request) error {
	action := actGetBucketAcl
	if req.key != "" {
		action = versionedAction(req, actGetObjectAcl, actGetObjectVersionAcl)
	}
	b, err := s.bucketFor(req, req.bucket, req.key, action)
	if err != nil {
		return err
	}
	grants, ownerID := b.ACL, b.Owner
	if b.Ownership == ownershipEnforced {
		grants = nil
	}
	if req.key != "" {
		o, err := s.loadObject(w, req, req.bucket, req.key, req.query.Get("versionId"))
		if err != nil {
			return err
		}
		if req.query.Get("versionId") != "" {
			w.Header().Set("X-Amz-Version-Id", o.VersionID)
		}
		grants, ownerID = o.ACL, o.Owner
		if b.Ownership == ownershipEnforced {
			grants = nil
		}
	}
	return writeXML(w, http.StatusOK, aclXML{Xmlns: xmlns, Owner: ownerOf(ownerID), Grants: grantsXML(grants, ownerID)})
}

// putACL answers PutBucketAcl and PutObjectAcl.
func (s *Server) putACL(w http.ResponseWriter, req *request) error {
	action := actPutBucketAcl
	if req.key != "" {
		action = versionedAction(req, actPutObjectAcl, actPutObjectVersionAcl)
	}
	b, err := s.bucketFor(req, req.bucket, req.key, action)
	if err != nil {
		return err
	}
	grants, err := requestACL(req, b.Owner)
	if err != nil {
		return err
	}
	if b.Ownership == ownershipEnforced {
		if !ownerOnlyACL(grants, b.Owner) {
			return errACLNotSupported
		}
		grants = nil
	}
	if req.key == "" {
		if err := s.Meta.UpdateBucket(req.bucket, func(bk *meta.Bucket) error {
			bk.ACL = grants
			return nil
		}); err != nil {
			return err
		}
		w.WriteHeader(http.StatusOK)
		return nil
	}
	vid := req.query.Get("versionId")
	var version string
	err = s.Meta.UpdateObject(req.bucket, req.key, vid, func(o *meta.Object) error {
		o.ACL, version = grants, o.VersionID
		return nil
	})
	var dm *meta.DeleteMarkerError
	switch {
	case errors.As(err, &dm) && dm.Explicit:
		return s3err.MethodNotAllowed
	case errors.Is(err, meta.ErrObjectNotFound) && vid != "":
		return s3err.NoSuchVersion
	case err != nil:
		return err
	}
	if vid != "" {
		w.Header().Set("X-Amz-Version-Id", version)
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

type ownershipXML struct {
	XMLName xml.Name `xml:"OwnershipControls"`
	Xmlns   string   `xml:"xmlns,attr,omitempty"`
	Rules   []struct {
		ObjectOwnership string `xml:"ObjectOwnership"`
	} `xml:"Rule"`
}

func (s *Server) putOwnershipControls(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutOwnershipControls); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in ownershipXML
	if err := readXML(body, &in); err != nil {
		return err
	}
	if len(in.Rules) != 1 {
		return s3err.MalformedXML
	}
	v := in.Rules[0].ObjectOwnership
	switch v {
	case ownershipEnforced, ownershipPreferred, ownershipWriter:
	default:
		return s3err.MalformedXML
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Ownership = v
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getOwnershipControls(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetOwnershipControls)
	if err != nil {
		return err
	}
	if b.Ownership == "" {
		return errNoOwnershipControls
	}
	out := ownershipXML{Xmlns: xmlns}
	out.Rules = append(out.Rules, struct {
		ObjectOwnership string `xml:"ObjectOwnership"`
	}{b.Ownership})
	return writeXML(w, http.StatusOK, out)
}

func (s *Server) deleteOwnershipControls(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutOwnershipControls); err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Ownership = ""
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
