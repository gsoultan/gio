// Package lifecycle parses S3 bucket lifecycle configurations and decides
// which rules apply to an object and when.
//
// Expiration, NoncurrentVersionExpiration, Transition,
// NoncurrentVersionTransition, expired delete marker cleanup and
// AbortIncompleteMultipartUpload are supported.
package lifecycle

import (
	"bytes"
	"crypto/rand"
	"encoding/base32"
	"encoding/xml"
	"fmt"
	"strings"
	"time"
)

// AssignIDs gives every rule without an ID a random one, as S3 does.
func (c *Configuration) AssignIDs() {
	for i := range c.Rules {
		if c.Rules[i].ID == "" {
			b := make([]byte, 20)
			rand.Read(b)
			c.Rules[i].ID = base32.StdEncoding.EncodeToString(b)
		}
	}
}

// Configuration is a LifecycleConfiguration document.
type Configuration struct {
	XMLName xml.Name `xml:"LifecycleConfiguration"`
	Xmlns   string   `xml:"xmlns,attr,omitempty"`
	Rules   []Rule   `xml:"Rule"`
}

// Rule is one lifecycle rule.
type Rule struct {
	ID     string  `xml:"ID,omitempty"`
	Status string  `xml:"Status"`
	Prefix *string `xml:"Prefix"` // legacy form, instead of Filter
	Filter *Filter `xml:"Filter"`

	Expiration                     *Expiration            `xml:"Expiration"`
	NoncurrentVersionExpiration    *NoncurrentExpiration  `xml:"NoncurrentVersionExpiration"`
	AbortIncompleteMultipartUpload *AbortIncomplete       `xml:"AbortIncompleteMultipartUpload"`
	Transitions                    []Transition           `xml:"Transition"`
	NoncurrentVersionTransitions   []NoncurrentTransition `xml:"NoncurrentVersionTransition"`
}

// Transition changes the storage class of current versions.
type Transition struct {
	Days         *int   `xml:"Days"`
	Date         string `xml:"Date,omitempty"`
	StorageClass string `xml:"StorageClass"`
}

// NoncurrentTransition changes the storage class of noncurrent versions.
type NoncurrentTransition struct {
	NoncurrentDays          int    `xml:"NoncurrentDays"`
	NewerNoncurrentVersions int    `xml:"NewerNoncurrentVersions,omitempty"`
	StorageClass            string `xml:"StorageClass"`
}

// transitionClasses are the storage classes a rule can move objects to.
var transitionClasses = map[string]bool{
	"STANDARD_IA": true, "ONEZONE_IA": true, "INTELLIGENT_TIERING": true, "GLACIER": true,
	"DEEP_ARCHIVE": true, "GLACIER_IR": true, "REDUCED_REDUNDANCY": true,
}

// IsS3Class reports whether c is an S3 storage class a rule can
// transition to.
func IsS3Class(c string) bool { return transitionClasses[c] }

// validClass accepts the S3 classes and other upper-case names, which
// gio uses for remote tiers; the server checks those exist.
func validClass(c string) bool {
	if c == "" || c == "STANDARD" || len(c) > 64 {
		return false
	}
	for _, r := range c {
		if !('A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func parseDate(d string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, d)
	if err != nil {
		t, err = time.Parse("2006-01-02T15:04:05.000Z", d)
	}
	if err != nil || !t.Equal(t.Truncate(24*time.Hour)) {
		return t, bad("'Date' must be at midnight GMT")
	}
	return t, nil
}

// Filter selects the objects a rule applies to.
type Filter struct {
	Prefix                *string `xml:"Prefix"`
	Tag                   *Tag    `xml:"Tag"`
	ObjectSizeGreaterThan *int64  `xml:"ObjectSizeGreaterThan"`
	ObjectSizeLessThan    *int64  `xml:"ObjectSizeLessThan"`
	And                   *And    `xml:"And"`
}

// And combines filter conditions.
type And struct {
	Prefix                *string `xml:"Prefix"`
	Tags                  []Tag   `xml:"Tag"`
	ObjectSizeGreaterThan *int64  `xml:"ObjectSizeGreaterThan"`
	ObjectSizeLessThan    *int64  `xml:"ObjectSizeLessThan"`
}

// Tag is an object tag condition.
type Tag struct {
	Key   string `xml:"Key"`
	Value string `xml:"Value"`
}

// Expiration expires current versions.
type Expiration struct {
	Days                      int    `xml:"Days,omitempty"`
	Date                      string `xml:"Date,omitempty"`
	ExpiredObjectDeleteMarker *bool  `xml:"ExpiredObjectDeleteMarker"`
}

// NoncurrentExpiration removes noncurrent versions.
type NoncurrentExpiration struct {
	NoncurrentDays          int `xml:"NoncurrentDays"`
	NewerNoncurrentVersions int `xml:"NewerNoncurrentVersions,omitempty"`
}

// AbortIncomplete aborts stale multipart uploads.
type AbortIncomplete struct {
	DaysAfterInitiation int `xml:"DaysAfterInitiation"`
}

// Error is a validation error. Code is the S3 error code to return.
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Code + ": " + e.Msg }

func bad(format string, args ...any) error {
	return &Error{Code: "InvalidArgument", Msg: fmt.Sprintf(format, args...)}
}

// Parse parses and validates a lifecycle configuration.
func Parse(data []byte) (*Configuration, error) {
	var c Configuration
	if err := xml.NewDecoder(bytes.NewReader(data)).Decode(&c); err != nil {
		return nil, &Error{Code: "MalformedXML", Msg: "The XML you provided was not well-formed or did not validate against our published schema."}
	}
	if len(c.Rules) == 0 || len(c.Rules) > 1000 {
		return nil, &Error{Code: "MalformedXML", Msg: "A lifecycle configuration needs between 1 and 1000 rules."}
	}
	ids := map[string]bool{}
	for i := range c.Rules {
		r := &c.Rules[i]
		if len(r.ID) > 255 {
			return nil, bad("ID length should not exceed allowed limit of 255")
		}
		if r.ID != "" {
			if ids[r.ID] {
				return nil, bad("Rule ID must be unique. Found same ID for more than one rule")
			}
			ids[r.ID] = true
		}
		if r.Status != "Enabled" && r.Status != "Disabled" {
			return nil, &Error{Code: "MalformedXML", Msg: "Rule Status must be Enabled or Disabled."}
		}
		seen := map[string]bool{}
		for _, t := range r.Transitions {
			if !validClass(t.StorageClass) {
				return nil, &Error{Code: "InvalidStorageClass", Msg: "The storage class you specified is not valid"}
			}
			if seen[t.StorageClass] {
				return nil, bad("Found duplicate transition storage class: %s", t.StorageClass)
			}
			seen[t.StorageClass] = true
			if (t.Days == nil) == (t.Date == "") {
				return nil, &Error{Code: "MalformedXML", Msg: "Transition needs exactly one of Days or Date."}
			}
			if t.Days != nil && *t.Days < 0 {
				return nil, bad("'Days' in Transition action must be nonnegative")
			}
			if t.Date != "" {
				if _, err := parseDate(t.Date); err != nil {
					return nil, err
				}
			}
		}
		seen = map[string]bool{}
		for _, t := range r.NoncurrentVersionTransitions {
			if !validClass(t.StorageClass) {
				return nil, &Error{Code: "InvalidStorageClass", Msg: "The storage class you specified is not valid"}
			}
			if seen[t.StorageClass] {
				return nil, bad("Found duplicate transition storage class: %s", t.StorageClass)
			}
			seen[t.StorageClass] = true
			if t.NoncurrentDays < 0 {
				return nil, bad("'NoncurrentDays' in NoncurrentVersionTransition action must be nonnegative")
			}
			if t.NewerNoncurrentVersions < 0 || t.NewerNoncurrentVersions > 100 {
				return nil, bad("'NewerNoncurrentVersions' must be between 1 and 100")
			}
		}
		if r.Prefix != nil && r.Filter != nil {
			return nil, &Error{Code: "MalformedXML", Msg: "A rule cannot have both Prefix and Filter."}
		}
		if err := r.Filter.validate(); err != nil {
			return nil, err
		}
		if r.Expiration == nil && r.NoncurrentVersionExpiration == nil && r.AbortIncompleteMultipartUpload == nil &&
			len(r.Transitions) == 0 && len(r.NoncurrentVersionTransitions) == 0 {
			return nil, bad("At least one action needs to be specified in a rule")
		}
		if e := r.Expiration; e != nil {
			set := 0
			if e.Days != 0 {
				set++
			}
			if e.Date != "" {
				set++
			}
			if e.ExpiredObjectDeleteMarker != nil {
				set++
			}
			if set != 1 {
				return nil, &Error{Code: "MalformedXML", Msg: "Expiration needs exactly one of Days, Date or ExpiredObjectDeleteMarker."}
			}
			if e.Days < 0 {
				return nil, bad("'Days' for Expiration action must be a positive integer")
			}
			if e.Date != "" {
				t, err := time.Parse(time.RFC3339, e.Date)
				if err != nil {
					t, err = time.Parse("2006-01-02T15:04:05.000Z", e.Date)
				}
				if err != nil || !t.Equal(t.Truncate(24*time.Hour)) {
					return nil, bad("'Date' must be at midnight GMT")
				}
			}
			if e.ExpiredObjectDeleteMarker != nil && r.hasTagFilter() {
				return nil, bad("ExpiredObjectDeleteMarker cannot be specified with tags.")
			}
		}
		if n := r.NoncurrentVersionExpiration; n != nil {
			if n.NoncurrentDays <= 0 {
				return nil, bad("'NoncurrentDays' for NoncurrentVersionExpiration action must be a positive integer")
			}
			if n.NewerNoncurrentVersions < 0 || n.NewerNoncurrentVersions > 100 {
				return nil, bad("'NewerNoncurrentVersions' must be between 1 and 100")
			}
		}
		if a := r.AbortIncompleteMultipartUpload; a != nil {
			if a.DaysAfterInitiation <= 0 {
				return nil, bad("'DaysAfterInitiation' for AbortIncompleteMultipartUpload action must be a positive integer")
			}
			if r.hasTagFilter() {
				return nil, bad("AbortIncompleteMultipartUpload cannot be specified with tags.")
			}
		}
	}
	return &c, nil
}

func (f *Filter) validate() error {
	if f == nil {
		return nil
	}
	set := 0
	for _, b := range []bool{f.Prefix != nil, f.Tag != nil, f.ObjectSizeGreaterThan != nil, f.ObjectSizeLessThan != nil, f.And != nil} {
		if b {
			set++
		}
	}
	if set > 1 {
		return &Error{Code: "MalformedXML", Msg: "Filter can have only one of Prefix, Tag, ObjectSize or And."}
	}
	if f.And != nil {
		seen := map[string]bool{}
		for _, t := range f.And.Tags {
			if seen[t.Key] {
				return bad("Duplicate Tag Keys are not allowed.")
			}
			seen[t.Key] = true
		}
	}
	return nil
}

func (r *Rule) hasTagFilter() bool {
	return r.Filter != nil && (r.Filter.Tag != nil || (r.Filter.And != nil && len(r.Filter.And.Tags) > 0))
}

// Enabled reports whether the rule is active.
func (r *Rule) Enabled() bool { return r.Status == "Enabled" }

// KeyPrefix returns the key prefix the rule is limited to.
func (r *Rule) KeyPrefix() string {
	switch {
	case r.Prefix != nil:
		return *r.Prefix
	case r.Filter == nil:
		return ""
	case r.Filter.Prefix != nil:
		return *r.Filter.Prefix
	case r.Filter.And != nil && r.Filter.And.Prefix != nil:
		return *r.Filter.And.Prefix
	}
	return ""
}

// Matches reports whether the rule's filter selects an object.
func (r *Rule) Matches(key string, tags map[string]string, size int64) bool {
	if !strings.HasPrefix(key, r.KeyPrefix()) {
		return false
	}
	f := r.Filter
	if f == nil {
		return true
	}
	sizeOK := func(gt, lt *int64) bool {
		return (gt == nil || size > *gt) && (lt == nil || size < *lt)
	}
	if f.Tag != nil && tags[f.Tag.Key] != f.Tag.Value {
		return false
	}
	if !sizeOK(f.ObjectSizeGreaterThan, f.ObjectSizeLessThan) {
		return false
	}
	if a := f.And; a != nil {
		for _, t := range a.Tags {
			if v, ok := tags[t.Key]; !ok || v != t.Value {
				return false
			}
		}
		if !sizeOK(a.ObjectSizeGreaterThan, a.ObjectSizeLessThan) {
			return false
		}
	}
	return true
}

// After returns when something that started at t expires after days days.
// With the standard 24-hour day, S3 rounds up to the next midnight UTC; a
// shorter day (for tests) is used as is.
func After(t time.Time, days int, day time.Duration) time.Time {
	if day <= 0 {
		day = 24 * time.Hour
	}
	exp := t.Add(time.Duration(days) * day)
	if day == 24*time.Hour {
		midnight := exp.UTC().Truncate(24 * time.Hour)
		if midnight.Before(exp) {
			midnight = midnight.Add(24 * time.Hour)
		}
		return midnight
	}
	return exp
}

// ExpiresAt returns when a current object version expires under the rule,
// and false if the rule does not expire current versions.
func (r *Rule) ExpiresAt(modified time.Time, day time.Duration) (time.Time, bool) {
	e := r.Expiration
	if e == nil {
		return time.Time{}, false
	}
	if e.Days > 0 {
		return After(modified, e.Days, day), true
	}
	if e.Date != "" {
		t, err := time.Parse(time.RFC3339, e.Date)
		if err != nil {
			t, err = time.Parse("2006-01-02T15:04:05.000Z", e.Date)
		}
		return t, err == nil
	}
	return time.Time{}, false
}

// TransitionDue returns the storage class the rule's transitions put a
// current version written at modified in by now, and false if none is
// due yet. When several are due, the latest one wins.
func (r *Rule) TransitionDue(modified, now time.Time, day time.Duration) (string, bool) {
	var best time.Time
	class := ""
	for _, t := range r.Transitions {
		var at time.Time
		switch {
		case t.Days != nil:
			at = After(modified, *t.Days, day)
		default:
			d, err := parseDate(t.Date)
			if err != nil {
				continue
			}
			at = d
		}
		if !now.Before(at) && (class == "" || at.After(best)) {
			best, class = at, t.StorageClass
		}
	}
	return class, class != ""
}

// NoncurrentTransitionDue is TransitionDue for a version that became
// noncurrent at since and has newer noncurrent versions newer of them.
func (r *Rule) NoncurrentTransitionDue(since, now time.Time, newer int, day time.Duration) (string, bool) {
	var best time.Time
	class := ""
	for _, t := range r.NoncurrentVersionTransitions {
		if newer < t.NewerNoncurrentVersions {
			continue
		}
		at := After(since, t.NoncurrentDays, day)
		if !now.Before(at) && (class == "" || at.After(best)) {
			best, class = at, t.StorageClass
		}
	}
	return class, class != ""
}
