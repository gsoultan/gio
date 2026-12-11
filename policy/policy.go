// Package policy parses and evaluates S3 bucket policies, the IAM-style
// JSON documents set with PutBucketPolicy.
//
// Evaluation follows AWS: an explicit Deny in any matching statement wins,
// otherwise a matching Allow grants access, otherwise the policy has no
// opinion and the caller falls back to ownership.
package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Decision is the outcome of evaluating a policy.
type Decision int

// Decisions, from weakest to strongest.
const (
	// Default means no statement matched.
	Default Decision = iota
	Allow
	Deny
)

func (d Decision) String() string {
	switch d {
	case Allow:
		return "Allow"
	case Deny:
		return "Deny"
	}
	return "Default"
}

// Policy is a parsed bucket policy.
type Policy struct {
	Version    string      `json:"Version,omitempty"`
	ID         string      `json:"Id,omitempty"`
	Statements []Statement `json:"Statement"`
}

// Statement is one policy statement.
type Statement struct {
	Sid          string     `json:"Sid,omitempty"`
	Effect       string     `json:"Effect"`
	Principal    *Principal `json:"Principal,omitempty"`
	NotPrincipal *Principal `json:"NotPrincipal,omitempty"`
	Action       Strings    `json:"Action,omitempty"`
	NotAction    Strings    `json:"NotAction,omitempty"`
	Resource     Strings    `json:"Resource,omitempty"`
	NotResource  Strings    `json:"NotResource,omitempty"`
	// Condition maps an operator to condition keys and their values.
	Condition map[string]map[string]Strings `json:"Condition,omitempty"`
}

// Strings is a JSON value that may be a single string or a list. Numbers
// and booleans are kept in their text form.
type Strings []string

// UnmarshalJSON implements json.Unmarshaler.
func (s *Strings) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '[' {
		var raw []json.RawMessage
		if err := json.Unmarshal(b, &raw); err != nil {
			return err
		}
		out := make(Strings, 0, len(raw))
		for _, r := range raw {
			v, err := scalar(r)
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		*s = out
		return nil
	}
	v, err := scalar(b)
	if err != nil {
		return err
	}
	*s = Strings{v}
	return nil
}

func scalar(b json.RawMessage) (string, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "", err
	}
	switch t := v.(type) {
	case string:
		return t, nil
	case bool:
		return strconv.FormatBool(t), nil
	case float64:
		return strings.TrimSpace(string(b)), nil
	}
	return "", errors.New("expected a string")
}

// Principal is "*" or a map such as {"AWS": ["..."]}.
type Principal struct {
	Any bool
	// IDs are the AWS and CanonicalUser principals.
	IDs []string
}

// UnmarshalJSON implements json.Unmarshaler.
func (p *Principal) UnmarshalJSON(b []byte) error {
	var star string
	if json.Unmarshal(b, &star) == nil {
		if star != "*" {
			return errors.New(`Principal must be "*" or an object`)
		}
		p.Any = true
		return nil
	}
	var m map[string]Strings
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	for k, vs := range m {
		switch k {
		case "AWS", "CanonicalUser":
		default:
			return fmt.Errorf("unsupported principal type %q", k)
		}
		for _, v := range vs {
			if v == "*" {
				p.Any = true
			}
			p.IDs = append(p.IDs, v)
		}
	}
	return nil
}

// MarshalJSON implements json.Marshaler.
func (p Principal) MarshalJSON() ([]byte, error) {
	if p.Any && len(p.IDs) == 0 {
		return []byte(`"*"`), nil
	}
	return json.Marshal(map[string][]string{"AWS": p.IDs})
}

func (p *Principal) matches(ids []string) bool {
	if p.Any {
		return true
	}
	for _, want := range p.IDs {
		for _, id := range ids {
			if want == id {
				return true
			}
		}
	}
	return false
}

// Request is the context a policy is evaluated against.
type Request struct {
	// Principals are every name the caller is known by, such as the account
	// id, the access key and their ARN forms. Empty for anonymous callers.
	Principals []string
	// Action is the S3 action, such as "s3:GetObject".
	Action string
	// Resource is the ARN, such as "arn:aws:s3:::bucket/key".
	Resource string
	// Conditions holds condition key values. Keys are lower-case.
	Conditions map[string][]string
}

// Evaluate returns the policy's decision for r.
func (p *Policy) Evaluate(r Request) Decision {
	d := Default
	for i := range p.Statements {
		st := &p.Statements[i]
		if !st.matches(r) {
			continue
		}
		if st.Effect == "Deny" {
			return Deny
		}
		d = Allow
	}
	return d
}

func (st *Statement) matches(r Request) bool {
	switch {
	case st.Principal != nil && !st.Principal.matches(r.Principals):
		return false
	case st.NotPrincipal != nil && st.NotPrincipal.matches(r.Principals):
		return false
	case len(st.Action) > 0 && !anyMatch(st.Action, r.Action, true):
		return false
	case len(st.NotAction) > 0 && anyMatch(st.NotAction, r.Action, true):
		return false
	case len(st.Resource) > 0 && !anyMatch(st.Resource, r.Resource, false):
		return false
	case len(st.NotResource) > 0 && anyMatch(st.NotResource, r.Resource, false):
		return false
	}
	for op, kv := range st.Condition {
		for key, values := range kv {
			if !evalCondition(op, strings.ToLower(key), values, r.Conditions) {
				return false
			}
		}
	}
	return true
}

func anyMatch(patterns []string, s string, fold bool) bool {
	for _, p := range patterns {
		if fold {
			if Match(strings.ToLower(p), strings.ToLower(s)) {
				return true
			}
		} else if Match(p, s) {
			return true
		}
	}
	return false
}

// Match reports whether s matches pattern, where '*' matches any run of
// characters and '?' matches exactly one.
func Match(pattern, s string) bool {
	px, sx := 0, 0
	nextPx, nextSx := -1, -1
	for px < len(pattern) || sx < len(s) {
		if px < len(pattern) {
			switch c := pattern[px]; c {
			case '*':
				nextPx, nextSx = px, sx+1
				px++
				continue
			case '?':
				if sx < len(s) {
					px++
					sx++
					continue
				}
			default:
				if sx < len(s) && s[sx] == c {
					px++
					sx++
					continue
				}
			}
		}
		if nextSx > 0 && nextSx <= len(s) {
			px, sx = nextPx, nextSx
			continue
		}
		return false
	}
	return true
}

// Condition operators gio understands, without IfExists and set prefixes.
var operators = map[string]bool{
	"StringEquals": true, "StringNotEquals": true,
	"StringEqualsIgnoreCase": true, "StringNotEqualsIgnoreCase": true,
	"StringLike": true, "StringNotLike": true,
	"NumericEquals": true, "NumericNotEquals": true,
	"NumericLessThan": true, "NumericLessThanEquals": true,
	"NumericGreaterThan": true, "NumericGreaterThanEquals": true,
	"DateEquals": true, "DateNotEquals": true,
	"DateLessThan": true, "DateLessThanEquals": true,
	"DateGreaterThan": true, "DateGreaterThanEquals": true,
	"Bool": true, "IpAddress": true, "NotIpAddress": true,
	"ArnEquals": true, "ArnLike": true, "ArnNotEquals": true, "ArnNotLike": true,
	"Null": true,
}

// splitOperator strips ForAnyValue:/ForAllValues: and IfExists.
func splitOperator(op string) (base, set string, ifExists bool) {
	if s, rest, ok := strings.Cut(op, ":"); ok {
		set, op = s, rest
	}
	if strings.HasSuffix(op, "IfExists") && op != "IfExists" {
		op, ifExists = strings.TrimSuffix(op, "IfExists"), true
	}
	return op, set, ifExists
}

func negated(op string) bool {
	return strings.Contains(op, "Not")
}

func evalCondition(op, key string, want []string, ctx map[string][]string) bool {
	base, set, ifExists := splitOperator(op)
	have, present := ctx[key]
	if base == "Null" {
		isNull := len(want) > 0 && strings.EqualFold(want[0], "true")
		return isNull == !present
	}
	if !present || len(have) == 0 {
		return ifExists || negated(base)
	}
	one := func(v string) bool {
		for _, w := range want {
			if compare(base, v, w) {
				return true
			}
		}
		return false
	}
	if negated(base) {
		// The negated form holds when no value matches the positive form.
		pos := strings.Replace(base, "Not", "", 1)
		if base == "NotIpAddress" {
			pos = "IpAddress"
		}
		match := func(v string) bool {
			for _, w := range want {
				if compare(pos, v, w) {
					return true
				}
			}
			return false
		}
		if set == "ForAllValues" {
			for _, v := range have {
				if match(v) {
					return false
				}
			}
			return true
		}
		for _, v := range have {
			if match(v) {
				return false
			}
		}
		return true
	}
	if set == "ForAllValues" {
		for _, v := range have {
			if !one(v) {
				return false
			}
		}
		return true
	}
	for _, v := range have {
		if one(v) {
			return true
		}
	}
	return false
}

func compare(op, have, want string) bool {
	switch op {
	case "StringEquals", "ArnEquals":
		return have == want
	case "StringEqualsIgnoreCase":
		return strings.EqualFold(have, want)
	case "StringLike", "ArnLike":
		return Match(want, have)
	case "Bool":
		return strings.EqualFold(have, want)
	case "IpAddress":
		ip := net.ParseIP(have)
		if ip == nil {
			return false
		}
		if !strings.Contains(want, "/") {
			return ip.Equal(net.ParseIP(want))
		}
		_, n, err := net.ParseCIDR(want)
		return err == nil && n.Contains(ip)
	}
	if strings.HasPrefix(op, "Numeric") {
		a, err1 := strconv.ParseFloat(have, 64)
		b, err2 := strconv.ParseFloat(want, 64)
		if err1 != nil || err2 != nil {
			return false
		}
		return cmpOrdered(strings.TrimPrefix(op, "Numeric"), a, b)
	}
	if strings.HasPrefix(op, "Date") {
		a, ok1 := parseDate(have)
		b, ok2 := parseDate(want)
		if !ok1 || !ok2 {
			return false
		}
		return cmpOrdered(strings.TrimPrefix(op, "Date"), float64(a.UnixNano()), float64(b.UnixNano()))
	}
	return false
}

func cmpOrdered(rel string, a, b float64) bool {
	switch rel {
	case "Equals":
		return a == b
	case "LessThan":
		return a < b
	case "LessThanEquals":
		return a <= b
	case "GreaterThan":
		return a > b
	case "GreaterThanEquals":
		return a >= b
	}
	return false
}

func parseDate(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(n, 0), true
	}
	return time.Time{}, false
}

// Error describes why a policy document was rejected.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func invalid(format string, args ...any) error { return &Error{Msg: fmt.Sprintf(format, args...)} }

// MaxSize is the largest bucket policy S3 accepts, in bytes.
const MaxSize = 20 << 10

// Parse parses and validates a bucket policy for bucket.
func Parse(data []byte, bucket string) (*Policy, error) { return parse(data, bucket, false) }

// ParseIdentity parses and validates an identity policy: a role's policy
// or an STS session policy. It names no principal, and its resources can
// be any bucket or object.
func ParseIdentity(data []byte) (*Policy, error) { return parse(data, "", true) }

func parse(data []byte, bucket string, identity bool) (*Policy, error) {
	if len(data) > MaxSize {
		return nil, invalid("Policies must be no larger than 20 KB")
	}
	var p Policy
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, invalid("Policies must be valid JSON and the first byte must be '{': %v", err)
	}
	switch p.Version {
	case "", "2012-10-17", "2008-10-17":
	default:
		return nil, invalid("The policy must contain a valid version string")
	}
	if len(p.Statements) == 0 {
		return nil, invalid("Missing required field Statement")
	}
	sids := map[string]bool{}
	for i := range p.Statements {
		st := &p.Statements[i]
		if st.Sid != "" {
			if sids[st.Sid] {
				return nil, invalid("Statement IDs (SID) in a single policy must be unique")
			}
			sids[st.Sid] = true
		}
		if st.Effect != "Allow" && st.Effect != "Deny" {
			return nil, invalid("Invalid effect: %q", st.Effect)
		}
		switch {
		case identity && (st.Principal != nil || st.NotPrincipal != nil):
			return nil, invalid("Identity policies must not name a Principal")
		case !identity && (st.Principal == nil) == (st.NotPrincipal == nil):
			return nil, invalid("Statement must have exactly one of Principal or NotPrincipal")
		}
		if st.NotPrincipal != nil && st.Effect == "Allow" {
			return nil, invalid("NotPrincipal is only allowed with Effect Deny")
		}
		if (len(st.Action) == 0) == (len(st.NotAction) == 0) {
			return nil, invalid("Statement must have exactly one of Action or NotAction")
		}
		if (len(st.Resource) == 0) == (len(st.NotResource) == 0) {
			return nil, invalid("Statement must have exactly one of Resource or NotResource")
		}
		for _, a := range append(append(Strings{}, st.Action...), st.NotAction...) {
			if a != "*" && !strings.HasPrefix(strings.ToLower(a), "s3:") {
				return nil, invalid("Policy has invalid action: %s", a)
			}
		}
		for _, r := range append(append(Strings{}, st.Resource...), st.NotResource...) {
			if identity && strings.HasPrefix(r, "arn:aws:s3:::") || r == "*" && identity {
				continue
			}
			if !resourceInBucket(r, bucket) {
				return nil, invalid("Policy has invalid resource: %s", r)
			}
		}
		for op := range st.Condition {
			base, set, _ := splitOperator(op)
			if !operators[base] || (set != "" && set != "ForAnyValue" && set != "ForAllValues") {
				return nil, invalid("Policy has an invalid condition operator: %s", op)
			}
		}
	}
	return &p, nil
}

// resourceInBucket reports whether an ARN pattern can only name bucket or
// its objects, as S3 requires of bucket policies.
func resourceInBucket(r, bucket string) bool {
	const prefix = "arn:aws:s3:::"
	if !strings.HasPrefix(r, prefix) {
		return false
	}
	rest := strings.TrimPrefix(r, prefix)
	name, _, _ := strings.Cut(rest, "/")
	return Match(name, bucket)
}

// BucketARN returns the ARN of a bucket.
func BucketARN(bucket string) string { return "arn:aws:s3:::" + bucket }

// ObjectARN returns the ARN of an object.
func ObjectARN(bucket, key string) string { return "arn:aws:s3:::" + bucket + "/" + key }

// IsPublic reports whether the policy allows anyone at all, with no
// condition, to do something. GetBucketPolicyStatus reports it.
func (p *Policy) IsPublic() bool {
	for _, st := range p.Statements {
		if st.Effect == "Allow" && st.Principal != nil && st.Principal.Any && len(st.Condition) == 0 {
			return true
		}
	}
	return false
}
