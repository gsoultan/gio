package s3api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const salesCSV = `region,product,units,price
north,apple,10,1.5
south,"pear, green",4,2.25
north,plum,7,3
east,apple,,1.5
`

func (e *env) selectRows(t *testing.T, key, sql string, in *types.InputSerialization, out *types.OutputSerialization, scan *types.ScanRange) (string, *types.Stats, error) {
	t.Helper()
	ctx := context.Background()
	resp, err := e.client.SelectObjectContent(ctx, &s3.SelectObjectContentInput{
		Bucket: aws.String("data"), Key: aws.String(key), Expression: aws.String(sql), ExpressionType: types.ExpressionTypeSql,
		InputSerialization: in, OutputSerialization: out, ScanRange: scan,
		RequestProgress: &types.RequestProgress{Enabled: aws.Bool(true)},
	})
	if err != nil {
		return "", nil, err
	}
	stream := resp.GetStream()
	defer stream.Close()
	var b strings.Builder
	var stats *types.Stats
	for ev := range stream.Events() {
		switch v := ev.(type) {
		case *types.SelectObjectContentEventStreamMemberRecords:
			b.Write(v.Value.Payload)
		case *types.SelectObjectContentEventStreamMemberStats:
			stats = v.Value.Details
		}
	}
	return b.String(), stats, stream.Err()
}

func csvIn(header types.FileHeaderInfo) *types.InputSerialization {
	return &types.InputSerialization{CSV: &types.CSVInput{FileHeaderInfo: header}}
}

var csvOut = &types.OutputSerialization{CSV: &types.CSVOutput{}}
var jsonOut = &types.OutputSerialization{JSON: &types.JSONOutput{}}

func TestSelectObjectContent(t *testing.T) {
	e := newEnv(t)
	e.mkBucket("data")
	e.put("data", "sales.csv", salesCSV)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(salesCSV))
	zw.Close()
	e.put("data", "sales.csv.gz", gz.String())
	e.put("data", "events.json", `{"user":{"name":"ann","tags":["a","b"]},"n":3}
{"user":{"name":"bob","tags":[]},"n":5}
{"user":{"name":"cy"},"n":null}
`)
	e.put("data", "doc.json", `{"items":[{"id":1,"ok":true},{"id":2,"ok":false},{"id":3,"ok":true}]}`)

	cases := []struct {
		name, key, sql string
		in             *types.InputSerialization
		out            *types.OutputSerialization
		want           string
	}{
		{"star", "sales.csv", "SELECT * FROM S3Object", csvIn(types.FileHeaderInfoNone), csvOut,
			"region,product,units,price\nnorth,apple,10,1.5\nsouth,\"pear, green\",4,2.25\nnorth,plum,7,3\neast,apple,,1.5\n"},
		{"where and header names", "sales.csv", "SELECT s.product, s.units FROM S3Object s WHERE s.region = 'north' AND CAST(s.units AS INT) > 8",
			csvIn(types.FileHeaderInfoUse), csvOut, "apple,10\n"},
		{"positional", "sales.csv", "SELECT _2 FROM S3Object WHERE _1 LIKE 's%'", csvIn(types.FileHeaderInfoIgnore), csvOut, "\"pear, green\"\n"},
		{"aggregates", "sales.csv", "SELECT COUNT(*), SUM(CAST(units AS INT)), MAX(price), AVG(CAST(price AS FLOAT)) FROM S3Object WHERE units <> ''",
			csvIn(types.FileHeaderInfoUse), csvOut, "3,21,3,2.25\n"},
		{"count where null", "sales.csv", "SELECT COUNT(*) FROM S3Object s WHERE s.units = ''", csvIn(types.FileHeaderInfoUse), csvOut, "1\n"},
		{"limit and functions", "sales.csv", "SELECT UPPER(region) || '-' || LOWER(product) AS id FROM S3Object LIMIT 2",
			csvIn(types.FileHeaderInfoUse), jsonOut, "{\"id\":\"NORTH-apple\"}\n{\"id\":\"SOUTH-pear, green\"}\n"},
		{"in and between", "sales.csv", "SELECT product FROM S3Object WHERE region IN ('east','south') OR CAST(units AS INT) BETWEEN 6 AND 8",
			csvIn(types.FileHeaderInfoUse), csvOut, "\"pear, green\"\nplum\napple\n"},
		{"case", "sales.csv", "SELECT product, CASE WHEN CAST(price AS FLOAT) >= 2 THEN 'dear' ELSE 'cheap' END FROM S3Object",
			csvIn(types.FileHeaderInfoUse), csvOut, "apple,cheap\n\"pear, green\",dear\nplum,dear\napple,cheap\n"},
		{"gzip", "sales.csv.gz", "SELECT COUNT(*) FROM S3Object", &types.InputSerialization{CompressionType: types.CompressionTypeGzip,
			CSV: &types.CSVInput{FileHeaderInfo: types.FileHeaderInfoUse}}, csvOut, "4\n"},
		{"json lines nested", "events.json", "SELECT s.user.name, s.user.tags[1] AS second FROM S3Object s WHERE s.n > 2",
			&types.InputSerialization{JSON: &types.JSONInput{Type: types.JSONTypeLines}}, jsonOut,
			"{\"name\":\"ann\",\"second\":\"b\"}\n{\"name\":\"bob\"}\n"},
		{"json missing and null", "events.json", "SELECT s.user.name FROM S3Object s WHERE s.n IS NULL",
			&types.InputSerialization{JSON: &types.JSONInput{Type: types.JSONTypeLines}}, csvOut, "cy\n"},
		{"json document path", "doc.json", "SELECT i.id FROM S3Object[*].items[*] i WHERE i.ok = true",
			&types.InputSerialization{JSON: &types.JSONInput{Type: types.JSONTypeDocument}}, csvOut, "1\n3\n"},
		{"json star keeps order", "events.json", "SELECT * FROM S3Object LIMIT 1",
			&types.InputSerialization{JSON: &types.JSONInput{Type: types.JSONTypeLines}}, jsonOut,
			"{\"user\":{\"name\":\"ann\",\"tags\":[\"a\",\"b\"]},\"n\":3}\n"},
	}
	for _, c := range cases {
		got, stats, err := e.selectRows(t, c.key, c.sql, c.in, c.out, nil)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
		if stats == nil || aws.ToInt64(stats.BytesReturned) != int64(len(got)) {
			t.Errorf("%s: stats %+v", c.name, stats)
		}
	}

	// Scan ranges process the records that start inside the range.
	lines := "a,1\nb,2\nc,3\nd,4\n"
	e.put("data", "range.csv", lines)
	for _, r := range []struct {
		start, end int64
		want       string
	}{{0, 3, "a\n"}, {0, 4, "a\nb\n"}, {4, 4, "b\n"}, {5, 9, "c\n"}, {1, 100, "b\nc\nd\n"}} {
		got, _, err := e.selectRows(t, "range.csv", "SELECT _1 FROM S3Object", csvIn(types.FileHeaderInfoNone), csvOut,
			&types.ScanRange{Start: aws.Int64(r.start), End: aws.Int64(r.end)})
		if err != nil || got != r.want {
			t.Errorf("scan range %d-%d: %q %v, want %q", r.start, r.end, got, err, r.want)
		}
	}

	// Bad queries fail before streaming, with S3 Select error codes.
	_, _, err := e.selectRows(t, "sales.csv", "SELECT FROM S3Object", csvIn(types.FileHeaderInfoUse), csvOut, nil)
	if errCode(err) != "ParseUnexpectedToken" {
		t.Errorf("syntax error: %v", err)
	}
	_, _, err = e.selectRows(t, "sales.csv", "SELECT COUNT(*), region FROM S3Object", csvIn(types.FileHeaderInfoUse), csvOut, nil)
	if errCode(err) != "InvalidAggregate" {
		t.Errorf("mixed aggregate: %v", err)
	}
	// Errors found while scanning end the stream with an error event.
	_, _, err = e.selectRows(t, "sales.csv", "SELECT CAST(product AS INT) FROM S3Object", csvIn(types.FileHeaderInfoUse), csvOut, nil)
	if err == nil || !strings.Contains(err.Error(), "CastFailed") {
		t.Errorf("cast failure: %v", err)
	}
}
