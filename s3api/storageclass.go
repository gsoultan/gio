package s3api

import (
	"net/http"
	"strings"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

const classStandard = "STANDARD"

// s3Classes are the storage classes S3 clients may name. gio keeps every
// class on its own disks unless lifecycle moves a version to a tier.
var s3Classes = map[string]bool{
	classStandard: true, "REDUCED_REDUNDANCY": true, "STANDARD_IA": true, "ONEZONE_IA": true,
	"INTELLIGENT_TIERING": true, "GLACIER": true, "DEEP_ARCHIVE": true, "GLACIER_IR": true,
	"OUTPOSTS": true, "SNOW": true, "EXPRESS_ONEZONE": true,
}

// storageClass reads x-amz-storage-class. STANDARD is stored as "".
func storageClass(h http.Header) (string, error) {
	c := h.Get("X-Amz-Storage-Class")
	if c == "" || c == classStandard {
		return "", nil
	}
	if !s3Classes[c] {
		return "", s3err.InvalidStorageClass
	}
	return c, nil
}

// classOf is the storage class an object version reports.
func classOf(o *meta.Object) string {
	if o.StorageClass == "" {
		return classStandard
	}
	return o.StorageClass
}

const hdrWebsiteRedirect = "X-Amz-Website-Redirect-Location"

// websiteRedirect reads x-amz-website-redirect-location, which must be a
// path in the bucket or an http(s) URL.
func websiteRedirect(h http.Header) (string, error) {
	v := h.Get(hdrWebsiteRedirect)
	if v == "" {
		return "", nil
	}
	if !strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
		return "", s3err.InvalidArgument.WithMessage("The website redirect location must have a prefix of 'http://' or 'https://' or '/'.")
	}
	if len(v) > 2048 {
		return "", s3err.InvalidArgument.WithMessage("The length of the website redirect location cannot exceed 2,048 characters.")
	}
	return v, nil
}
