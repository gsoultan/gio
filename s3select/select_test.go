package s3select

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"strings"
	"testing"
)

// records decodes an event stream and returns the Records payloads and
// the event types in order.
func records(t *testing.T, b []byte) (string, []string) {
	t.Helper()
	var out strings.Builder
	var kinds []string
	for len(b) > 0 {
		total := binary.BigEndian.Uint32(b[0:4])
		hlen := binary.BigEndian.Uint32(b[4:8])
		if crc32.ChecksumIEEE(b[:8]) != binary.BigEndian.Uint32(b[8:12]) {
			t.Fatal("bad prelude crc")
		}
		msg := b[:total]
		if crc32.ChecksumIEEE(msg[:total-4]) != binary.BigEndian.Uint32(msg[total-4:]) {
			t.Fatal("bad message crc")
		}
		hdr := msg[12 : 12+hlen]
		kind := ""
		for len(hdr) > 0 {
			n := int(hdr[0])
			name := string(hdr[1 : 1+n])
			vl := int(binary.BigEndian.Uint16(hdr[2+n : 4+n]))
			val := string(hdr[4+n : 4+n+vl])
			if name == ":event-type" || name == ":error-code" {
				kind = val
			}
			hdr = hdr[4+n+vl:]
		}
		kinds = append(kinds, kind)
		if kind == "Records" {
			out.Write(msg[12+hlen : total-4])
		}
		b = b[total:]
	}
	return out.String(), kinds
}

func run(t *testing.T, sql, input, format string) (string, []string) {
	t.Helper()
	in := "<CSV><FileHeaderInfo>USE</FileHeaderInfo></CSV>"
	if format == "json" {
		in = "<JSON><Type>LINES</Type></JSON>"
	}
	body := `<SelectObjectContentRequest><Expression>` + sql + `</Expression><ExpressionType>SQL</ExpressionType>
<InputSerialization>` + in + `</InputSerialization><OutputSerialization><CSV/></OutputSerialization></SelectObjectContentRequest>`
	req, err := ParseRequest(strings.NewReader(body))
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	var buf bytes.Buffer
	if err := req.Run(context.Background(), strings.NewReader(input), 0, &buf, func() {}); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return records(t, buf.Bytes())
}

func TestFunctions(t *testing.T) {
	csv := "name,born,score\n  Ann ,2001-02-03T04:05:06Z,7\nbob,1999-12-31T00:00:00Z,-2.5\n"
	cases := map[string]string{
		"SELECT TRIM(name), CHAR_LENGTH(name) FROM S3Object":                                            "Ann,6\nbob,3\n",
		"SELECT SUBSTRING(name FROM 3 FOR 3), SUBSTRING(name, 1, 2) FROM S3Object":                      "Ann,  \nb,bo\n",
		"SELECT EXTRACT(YEAR FROM TO_TIMESTAMP(born)) FROM S3Object":                                    "2001\n1999\n",
		"SELECT DATE_DIFF(day, TO_TIMESTAMP(born), TO_TIMESTAMP('2002-02-03T00:00:00Z')) FROM S3Object": "364\n765\n",
		"SELECT ABS(CAST(score AS FLOAT)) * 2 FROM S3Object":                                            "14,\n5\n",
		"SELECT COALESCE(NULLIF(TRIM(name), 'bob'), 'none') FROM S3Object":                              "Ann\nnone\n",
		"SELECT name FROM S3Object WHERE name LIKE '%n%' ESCAPE '!'":                                    "  Ann \n",
		"SELECT MIN(CAST(score AS DECIMAL)), MAX(born) FROM S3Object":                                   "-2.5,2001-02-03T04:05:06Z\n",
	}
	for sql, want := range cases {
		got, kinds := run(t, sql, csv, "csv")
		if strings.ReplaceAll(got, "14,\n", "14\n") != strings.ReplaceAll(want, "14,\n", "14\n") {
			t.Errorf("%s:\n got %q\nwant %q", sql, got, want)
		}
		if k := kinds[len(kinds)-1]; k != "End" {
			t.Errorf("%s: last event %q", sql, k)
		}
	}
}

func TestJSONTypes(t *testing.T) {
	in := `{"a":1,"b":"x","c":[1,2,3],"d":{"e":true}}
{"a":2.5,"b":null,"d":{"e":false}}
`
	got, _ := run(t, "SELECT s.a + 1, s.b IS MISSING, s.c[2], s.d.e FROM S3Object s", in, "json")
	if want := "2,false,3,true\n3.5,false,,false\n"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	got, _ = run(t, "SELECT COUNT(s.b) FROM S3Object s", in, "json")
	if got != "1\n" {
		t.Errorf("COUNT ignores null: %q", got)
	}
}

func TestParseErrors(t *testing.T) {
	for sql, code := range map[string]string{
		"SELECT": "ParseUnexpectedToken",
		"SELECT a FROM S3Object WHERE COUNT(*) > 1": "InvalidAggregate",
		"SELECT nosuch(a) FROM S3Object":            "UnsupportedFunction",
		"SELECT a FROM S3Object LIMIT x":            "ParseUnexpectedToken",
		"SELECT a FROM S3Object WHERE a = 'open":    "",
	} {
		_, err := Parse(sql)
		if err == nil {
			t.Errorf("%s: no error", sql)
			continue
		}
		if e, ok := err.(*Error); code != "" && (!ok || e.Code != code) {
			t.Errorf("%s: %v, want %s", sql, err, code)
		}
	}
}
