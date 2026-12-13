package s3select

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/parquet-go/parquet-go"
)

// IsParquet reports whether the request reads Parquet input. Parquet
// needs random access to the object, so it runs with RunParquet.
func (q *Request) IsParquet() bool { return q.Input.Parquet != nil }

type countingReaderAt struct {
	r io.ReaderAt
	n atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.n.Add(int64(n))
	return n, err
}

// RunParquet executes the query over a Parquet object of size bytes read
// through r, and writes the event stream to w like Run.
func (q *Request) RunParquet(ctx context.Context, r io.ReaderAt, size int64, w io.Writer, flush func()) error {
	ew := &Writer{w: w, flush: flush}
	cr := &countingReaderAt{r: r}
	out := &resultWriter{req: q, ew: ew}
	var processed int64
	err := func() error {
		f, err := parquet.OpenFile(cr, size, parquet.SkipBloomFilters(true))
		if err != nil {
			return &Error{"ParquetParsingError", "The object is not a valid Parquet file: " + err.Error()}
		}
		for _, rg := range f.Metadata().RowGroups {
			processed += rg.TotalByteSize
		}
		return q.scanWith(ctx, out, func(handle func(record) (bool, error)) error {
			return q.scanParquet(f, handle)
		})
	}()
	if err == nil {
		err = out.flush(true)
	}
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			return ew.Error(e.Code, e.Message)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ew.Error("InternalError", err.Error())
	}
	scanned := cr.n.Load()
	if q.RequestProgress != nil && q.RequestProgress.Enabled {
		ew.Progress(scanned, processed, out.returned)
	}
	ew.Stats(scanned, processed, out.returned)
	return ew.End()
}

func (q *Request) scanParquet(f *parquet.File, handle func(record) (bool, error)) error {
	schema := f.Schema()
	r := parquet.NewReader(f)
	defer r.Close()
	for {
		m := map[string]any{}
		if err := r.Read(&m); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return &Error{"ParquetParsingError", err.Error()}
		}
		v := convertGroup(schema, m)
		more := true
		err := expand(v, q.query.From, func(x any) error {
			if !more {
				return nil
			}
			var herr error
			more, herr = handle(&jsonRecord{x})
			return herr
		})
		if err != nil || !more {
			return err
		}
	}
}

// convertGroup turns a reconstructed row or group into an object whose
// columns keep the schema's order, with S3 Select value types.
func convertGroup(node parquet.Node, m map[string]any) *object {
	o := &object{}
	for _, f := range node.Fields() {
		v, ok := m[f.Name()]
		if !ok {
			continue
		}
		o.set(f.Name(), convertValue(f, v))
	}
	return o
}

func convertValue(node parquet.Node, v any) any {
	if v == nil {
		return nil
	}
	lt := node.Type().LogicalType()
	switch x := v.(type) {
	case map[string]any:
		if lt != nil && lt.Map != nil {
			o := &object{}
			for k, val := range x {
				o.set(k, convertAny(val))
			}
			return o
		}
		return convertGroup(node, x)
	case []any:
		elem := listElement(node)
		out := make([]any, len(x))
		for i, e := range x {
			if elem != nil {
				out[i] = convertValue(elem, e)
			} else {
				out[i] = convertAny(e)
			}
		}
		return out
	}
	if lt != nil {
		switch {
		case lt.Timestamp != nil:
			n, ok := asInt64(v)
			if !ok {
				break
			}
			u := lt.Timestamp.Unit
			switch {
			case u.Nanos != nil:
				return time.Unix(0, n).UTC()
			case u.Micros != nil:
				return time.UnixMicro(n).UTC()
			default:
				return time.UnixMilli(n).UTC()
			}
		case lt.Date != nil:
			if n, ok := asInt64(v); ok {
				return time.Unix(n*86400, 0).UTC()
			}
		}
	}
	if node.Type().Kind() == parquet.Int96 {
		if b, ok := v.([]byte); ok && len(b) == 12 {
			// Legacy Impala timestamps: nanoseconds of day, Julian day.
			nanos := int64(0)
			for i := 7; i >= 0; i-- {
				nanos = nanos<<8 | int64(b[i])
			}
			julian := int64(b[8]) | int64(b[9])<<8 | int64(b[10])<<16 | int64(b[11])<<24
			return time.Unix((julian-2440588)*86400, nanos).UTC()
		}
	}
	return convertAny(v)
}

// listElement returns the element node of a LIST group, if node is one.
func listElement(node parquet.Node) parquet.Node {
	lt := node.Type().LogicalType()
	if lt == nil || lt.List == nil {
		if node.Repeated() && node.Leaf() {
			return parquet.Required(node)
		}
		return nil
	}
	fields := node.Fields()
	if len(fields) != 1 {
		return nil
	}
	rep := fields[0]
	if inner := rep.Fields(); !rep.Leaf() && len(inner) == 1 {
		return inner[0]
	}
	return rep
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case int:
		return int64(x), true
	case uint64:
		return int64(x), true
	case uint32:
		return int64(x), true
	case time.Time:
		return 0, false
	}
	return 0, false
}

// convertAny maps Go values onto the types the evaluator uses: nil,
// int64, float64, string, bool, time.Time, *object and []any.
func convertAny(v any) any {
	switch x := v.(type) {
	case nil, int64, float64, string, bool, time.Time:
		return x
	case int32:
		return int64(x)
	case int16:
		return int64(x)
	case int8:
		return int64(x)
	case int:
		return int64(x)
	case uint8:
		return int64(x)
	case uint16:
		return int64(x)
	case uint32:
		return int64(x)
	case uint64:
		return int64(x)
	case float32:
		return float64(x)
	case []byte:
		return string(x)
	case [16]byte:
		return fmt.Sprintf("%x-%x-%x-%x-%x", x[0:4], x[4:6], x[6:8], x[8:10], x[10:16])
	case map[string]any:
		o := &object{}
		for k, val := range x {
			o.set(k, convertAny(val))
		}
		return o
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = convertAny(e)
		}
		return out
	}
	return strings.TrimSpace(fmt.Sprint(v))
}
