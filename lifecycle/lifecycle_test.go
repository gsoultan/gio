package lifecycle

import (
	"testing"
	"time"
)

func TestParseAndMatch(t *testing.T) {
	c, err := Parse([]byte(`<LifecycleConfiguration>
	  <Rule><ID>logs</ID><Status>Enabled</Status>
	    <Filter><And><Prefix>logs/</Prefix><Tag><Key>tier</Key><Value>cold</Value></Tag><ObjectSizeGreaterThan>10</ObjectSizeGreaterThan></And></Filter>
	    <Expiration><Days>30</Days></Expiration></Rule>
	  <Rule><ID>legacy</ID><Status>Disabled</Status><Prefix>tmp/</Prefix>
	    <AbortIncompleteMultipartUpload><DaysAfterInitiation>7</DaysAfterInitiation></AbortIncompleteMultipartUpload></Rule>
	</LifecycleConfiguration>`))
	if err != nil {
		t.Fatal(err)
	}
	r := &c.Rules[0]
	if !r.Matches("logs/a", map[string]string{"tier": "cold"}, 11) {
		t.Error("should match")
	}
	if r.Matches("logs/a", map[string]string{"tier": "hot"}, 11) || r.Matches("logs/a", map[string]string{"tier": "cold"}, 10) || r.Matches("x/a", map[string]string{"tier": "cold"}, 11) {
		t.Error("matched too much")
	}
	if c.Rules[1].Enabled() || c.Rules[1].KeyPrefix() != "tmp/" {
		t.Error("legacy prefix rule")
	}
	mod := time.Date(2026, 3, 1, 15, 30, 0, 0, time.UTC)
	exp, ok := r.ExpiresAt(mod, 0)
	if !ok || !exp.Equal(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("expiry %v, want next midnight after 30 days", exp)
	}
}

func TestParseRejects(t *testing.T) {
	for _, doc := range []string{
		`<LifecycleConfiguration></LifecycleConfiguration>`,
		`<LifecycleConfiguration><Rule><Status>On</Status><Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`,
		`<LifecycleConfiguration><Rule><Status>Enabled</Status></Rule></LifecycleConfiguration>`,
		`<LifecycleConfiguration><Rule><Status>Enabled</Status><Expiration><Days>1</Days><Date>2026-01-01T00:00:00Z</Date></Expiration></Rule></LifecycleConfiguration>`,
		`<LifecycleConfiguration><Rule><Status>Enabled</Status><Expiration><Date>2026-01-01T10:00:00Z</Date></Expiration></Rule></LifecycleConfiguration>`,
		`<LifecycleConfiguration><Rule><ID>a</ID><Status>Enabled</Status><Expiration><Days>1</Days></Expiration></Rule><Rule><ID>a</ID><Status>Enabled</Status><Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`,
		`<LifecycleConfiguration><Rule><Status>Enabled</Status><Filter><Tag><Key>a</Key><Value>b</Value></Tag></Filter><AbortIncompleteMultipartUpload><DaysAfterInitiation>1</DaysAfterInitiation></AbortIncompleteMultipartUpload></Rule></LifecycleConfiguration>`,
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("accepted %s", doc)
		}
	}
}
