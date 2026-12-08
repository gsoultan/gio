package policy

import "testing"

func TestMatch(t *testing.T) {
	cases := []struct {
		p, s string
		want bool
	}{
		{"*", "", true},
		{"*", "anything", true},
		{"a*c", "abbbc", true},
		{"a*c", "abbb", false},
		{"a?c", "abc", true},
		{"a?c", "ac", false},
		{"arn:aws:s3:::b/*", "arn:aws:s3:::b/x/y", true},
		{"arn:aws:s3:::b/*", "arn:aws:s3:::b", false},
		{"*.jpg", "x.jpg.png", false},
		{"**", "x", true},
	}
	for _, c := range cases {
		if got := Match(c.p, c.s); got != c.want {
			t.Errorf("Match(%q, %q) = %v", c.p, c.s, got)
		}
	}
}

func TestEvaluate(t *testing.T) {
	p, err := Parse([]byte(`{
	  "Version": "2012-10-17",
	  "Statement": [
	    {"Effect": "Allow", "Principal": "*", "Action": ["s3:Get*"], "Resource": "arn:aws:s3:::b/*",
	     "Condition": {"IpAddress": {"aws:SourceIp": ["10.0.0.0/8"]}}},
	    {"Effect": "Deny", "Principal": {"AWS": "*"}, "Action": "s3:*", "Resource": ["arn:aws:s3:::b", "arn:aws:s3:::b/*"],
	     "Condition": {"Bool": {"aws:SecureTransport": "false"}, "StringNotEquals": {"aws:username": "admin"}}},
	    {"Effect": "Allow", "Principal": {"AWS": ["bob", "eve"]}, "NotAction": "s3:Delete*", "Resource": "arn:aws:s3:::b/shared/*"},
	    {"Effect": "Deny", "NotPrincipal": {"AWS": ["alice", "bob", "admin"]}, "Action": "s3:*", "Resource": "arn:aws:s3:::b/shared/*"}
	  ]}`), "b")
	if err != nil {
		t.Fatal(err)
	}
	req := func(principal, action, res, ip, secure, user string) Request {
		var ps []string
		if principal != "" {
			ps = []string{principal}
		}
		c := map[string][]string{"aws:sourceip": {ip}, "aws:securetransport": {secure}}
		if user != "" {
			c["aws:username"] = []string{user}
		}
		return Request{Principals: ps, Action: action, Resource: res, Conditions: c}
	}
	cases := []struct {
		name string
		r    Request
		want Decision
	}{
		{"internal https read", req("", "s3:GetObject", "arn:aws:s3:::b/k", "10.1.2.3", "true", ""), Allow},
		{"external read", req("", "s3:GetObject", "arn:aws:s3:::b/k", "8.8.8.8", "true", ""), Default},
		{"plain http denied", req("bob", "s3:GetObject", "arn:aws:s3:::b/k", "10.1.2.3", "false", "bob"), Deny},
		{"plain http admin", req("admin", "s3:GetObject", "arn:aws:s3:::b/k", "10.1.2.3", "false", "admin"), Allow},
		{"shared put", req("bob", "s3:PutObject", "arn:aws:s3:::b/shared/x", "8.8.8.8", "true", "bob"), Allow},
		{"shared delete", req("bob", "s3:DeleteObject", "arn:aws:s3:::b/shared/x", "8.8.8.8", "true", "bob"), Default},
		{"eve excluded", req("eve", "s3:PutObject", "arn:aws:s3:::b/shared/x", "8.8.8.8", "true", "eve"), Deny},
		{"action case", req("", "S3:GETOBJECT", "arn:aws:s3:::b/k", "10.0.0.1", "true", ""), Allow},
	}
	for _, c := range cases {
		if got := p.Evaluate(c.r); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	if p.IsPublic() {
		t.Error("an IP-restricted policy is not public")
	}
}

func TestParseRejects(t *testing.T) {
	for _, doc := range []string{
		`{}`,
		`{"Version": "2020-01-01", "Statement": [{"Effect": "Allow", "Principal": "*", "Action": "s3:*", "Resource": "arn:aws:s3:::b"}]}`,
		`{"Statement": [{"Effect": "Allow", "Action": "s3:*", "Resource": "arn:aws:s3:::b"}]}`,
		`{"Statement": [{"Effect": "Allow", "Principal": "*", "Action": "ec2:*", "Resource": "arn:aws:s3:::b"}]}`,
		`{"Statement": [{"Effect": "Allow", "Principal": "*", "Action": "s3:*", "Resource": "arn:aws:s3:::other"}]}`,
		`{"Statement": [{"Effect": "Allow", "Principal": "*", "Action": "s3:*", "Resource": "arn:aws:s3:::b", "Extra": 1}]}`,
		`{"Statement": [{"Sid": "x", "Effect": "Allow", "Principal": "*", "Action": "s3:*", "Resource": "arn:aws:s3:::b"},
		               {"Sid": "x", "Effect": "Allow", "Principal": "*", "Action": "s3:*", "Resource": "arn:aws:s3:::b"}]}`,
		`{"Statement": [{"Effect": "Allow", "NotPrincipal": {"AWS": "eve"}, "Action": "s3:*", "Resource": "arn:aws:s3:::b"}]}`,
	} {
		if _, err := Parse([]byte(doc), "b"); err == nil {
			t.Errorf("accepted %s", doc)
		}
	}
}
