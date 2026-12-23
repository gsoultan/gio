package s3api_test

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/parquet-go/parquet-go"
)

type pqAddress struct {
	City string `parquet:"city"`
	Zip  string `parquet:"zip,optional"`
}

type pqOrder struct {
	ID      int64     `parquet:"id"`
	Region  string    `parquet:"region,dict"`
	Units   *int32    `parquet:"units,optional"`
	Price   float64   `parquet:"price"`
	Paid    bool      `parquet:"paid"`
	At      time.Time `parquet:"at,timestamp(millisecond)"`
	Tags    []string  `parquet:"tags,list"`
	Address pqAddress `parquet:"address"`
}

func TestSelectParquet(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("data")
	i32 := func(n int32) *int32 { return &n }
	day := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var rows []pqOrder
	for i := 0; i < 5000; i++ {
		region := []string{"north", "south", "east"}[i%3]
		var units *int32
		if i%10 != 0 {
			units = i32(int32(i % 7))
		}
		rows = append(rows, pqOrder{ID: int64(i), Region: region, Units: units, Price: float64(i%100) / 4, Paid: i%2 == 0,
			At: day.Add(time.Duration(i) * time.Minute), Tags: []string{"t" + region}, Address: pqAddress{City: "c" + region}})
	}
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[pqOrder](&buf, parquet.Compression(&parquet.Snappy), parquet.MaxRowsPerRowGroup(1000))
	if _, err := w.Write(rows); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("data"), Key: aws.String("orders.parquet"),
		Body: bytes.NewReader(buf.Bytes()), ServerSideEncryption: types.ServerSideEncryptionAes256}); err != nil {
		t.Fatal(err)
	}
	pq := &types.InputSerialization{Parquet: &types.ParquetInput{}}

	got, stats, err := e.selectRows(t, "orders.parquet", "SELECT s.id, s.region, s.units, s.address.city, s.tags[0] FROM S3Object s WHERE s.id < 3", pq, jsonOut, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":0,"region":"north","units":null,"city":"cnorth","_5":"tnorth"}` + "\n" +
		`{"id":1,"region":"south","units":1,"city":"csouth","_5":"tsouth"}` + "\n" +
		`{"id":2,"region":"east","units":2,"city":"ceast","_5":"teast"}` + "\n"
	if got != want {
		t.Fatalf("rows:\n%s\nwant:\n%s", got, want)
	}
	if stats == nil || aws.ToInt64(stats.BytesScanned) == 0 || aws.ToInt64(stats.BytesReturned) != int64(len(want)) {
		t.Fatalf("stats: %+v", stats)
	}
	got, _, err = e.selectRows(t, "orders.parquet", "SELECT COUNT(*), SUM(s.units), MAX(s.price) FROM S3Object s WHERE s.region = 'north' AND s.paid", pq, csvOut, nil)
	if err != nil {
		t.Fatal(err)
	}
	var count, sum int
	for i := 0; i < 5000; i++ {
		if i%3 == 0 && i%2 == 0 {
			count++
			if i%10 != 0 {
				sum += i % 7
			}
		}
	}
	if want := strings.Join([]string{itoa(count), itoa(sum), "24.5"}, ",") + "\n"; got != want {
		t.Fatalf("aggregate: %q want %q", got, want)
	}
	got, _, err = e.selectRows(t, "orders.parquet", "SELECT s.id FROM S3Object s WHERE s.at >= CAST('2026-06-04T23:15:00Z' AS TIMESTAMP) LIMIT 2", pq, csvOut, nil)
	if err != nil || got != "4995\n4996\n" {
		t.Fatalf("timestamps: %q %v", got, err)
	}
	// Not a Parquet file.
	e.put("data", "x.parquet", "not parquet at all")
	if _, _, err := e.selectRows(t, "x.parquet", "SELECT * FROM S3Object", pq, csvOut, nil); err == nil || !strings.Contains(err.Error(), "ParquetParsingError") {
		t.Fatalf("bad file: %v", err)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
