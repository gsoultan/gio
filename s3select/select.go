// Package s3select runs S3 Select queries: SQL over CSV, JSON and Parquet
// objects, with results sent as an AWS event stream.
package s3select

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Request is a SelectObjectContentRequest.
type Request struct {
	XMLName        xml.Name `xml:"SelectObjectContentRequest"`
	Expression     string   `xml:"Expression"`
	ExpressionType string   `xml:"ExpressionType"`
	Input          struct {
		CompressionType string    `xml:"CompressionType"`
		CSV             *CSVInput `xml:"CSV"`
		JSON            *struct {
			Type string `xml:"Type"`
		} `xml:"JSON"`
		Parquet *struct{} `xml:"Parquet"`
	} `xml:"InputSerialization"`
	Output struct {
		CSV *struct {
			QuoteFields          string `xml:"QuoteFields"`
			QuoteEscapeCharacter string `xml:"QuoteEscapeCharacter"`
			RecordDelimiter      string `xml:"RecordDelimiter"`
			FieldDelimiter       string `xml:"FieldDelimiter"`
			QuoteCharacter       string `xml:"QuoteCharacter"`
		} `xml:"CSV"`
		JSON *struct {
			RecordDelimiter string `xml:"RecordDelimiter"`
		} `xml:"JSON"`
	} `xml:"OutputSerialization"`
	RequestProgress *struct {
		Enabled bool `xml:"Enabled"`
	} `xml:"RequestProgress"`
	ScanRange *struct {
		Start *int64 `xml:"Start"`
		End   *int64 `xml:"End"`
	} `xml:"ScanRange"`

	query *Query
}

// CSVInput describes CSV input.
type CSVInput struct {
	FileHeaderInfo             string `xml:"FileHeaderInfo"`
	Comments                   string `xml:"Comments"`
	QuoteEscapeCharacter       string `xml:"QuoteEscapeCharacter"`
	RecordDelimiter            string `xml:"RecordDelimiter"`
	FieldDelimiter             string `xml:"FieldDelimiter"`
	QuoteCharacter             string `xml:"QuoteCharacter"`
	AllowQuotedRecordDelimiter bool   `xml:"AllowQuotedRecordDelimiter"`
}

// MaxRequestSize bounds the request XML.
const MaxRequestSize = 256 << 10

func reqErr(code, format string, args ...any) error {
	return &Error{code, fmt.Sprintf(format, args...)}
}

// ParseRequest reads and checks a request. Its errors are *Error values
// to send as an ordinary S3 error response.
func ParseRequest(r io.Reader) (*Request, error) {
	var q Request
	if err := xml.NewDecoder(io.LimitReader(r, MaxRequestSize)).Decode(&q); err != nil {
		return nil, reqErr("MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema.")
	}
	if !strings.EqualFold(q.ExpressionType, "SQL") {
		return nil, reqErr("InvalidExpressionType", "The ExpressionType must be SQL.")
	}
	switch strings.ToUpper(q.Input.CompressionType) {
	case "", "NONE", "GZIP", "BZIP2":
	default:
		return nil, reqErr("InvalidCompressionFormat", "The compression type %s is not supported.", q.Input.CompressionType)
	}
	n := 0
	if q.Input.CSV != nil {
		n++
		c := q.Input.CSV
		switch strings.ToUpper(c.FileHeaderInfo) {
		case "", "NONE", "USE", "IGNORE":
		default:
			return nil, reqErr("InvalidFileHeaderInfo", "FileHeaderInfo must be USE, IGNORE or NONE.")
		}
		if c.QuoteCharacter != "" && c.QuoteCharacter != `"` {
			return nil, reqErr("InvalidQuoteFields", "Only \" is supported as the quote character.")
		}
		if len([]rune(c.FieldDelimiter)) > 1 || len([]rune(c.Comments)) > 1 {
			return nil, reqErr("InvalidFieldDelimiter", "Field delimiters and comment characters must be one character.")
		}
		switch c.RecordDelimiter {
		case "", "\n", "\r\n", "\r":
		default:
			if len(c.RecordDelimiter) != 1 {
				return nil, reqErr("InvalidRequestParameter", "The record delimiter must be one character or \\r\\n.")
			}
		}
	}
	if q.Input.JSON != nil {
		n++
		switch strings.ToUpper(q.Input.JSON.Type) {
		case "", "DOCUMENT", "LINES":
		default:
			return nil, reqErr("InvalidJsonType", "The JSON Type must be DOCUMENT or LINES.")
		}
	}
	if q.Input.Parquet != nil {
		n++
		switch strings.ToUpper(q.Input.CompressionType) {
		case "", "NONE":
		default:
			return nil, reqErr("InvalidCompressionFormat", "Parquet objects are compressed by column; CompressionType must be NONE.")
		}
		if q.ScanRange != nil {
			return nil, reqErr("UnsupportedScanRangeInput", "Scan ranges are not supported for Parquet input.")
		}
	}
	if n != 1 {
		return nil, reqErr("InvalidDataSource", "Specify exactly one of CSV, JSON or Parquet input.")
	}
	if (q.Output.CSV == nil) == (q.Output.JSON == nil) {
		return nil, reqErr("InvalidDataSource", "Specify exactly one of CSV or JSON output.")
	}
	if c := q.Output.CSV; c != nil {
		if len([]rune(c.FieldDelimiter)) > 1 || len([]rune(c.QuoteCharacter)) > 1 {
			return nil, reqErr("InvalidRequestParameter", "Output delimiters must be one character.")
		}
		switch strings.ToUpper(c.QuoteFields) {
		case "", "ASNEEDED", "ALWAYS":
		default:
			return nil, reqErr("InvalidQuoteFields", "QuoteFields must be ALWAYS or ASNEEDED.")
		}
	}
	if s := q.ScanRange; s != nil && s.Start != nil && s.End != nil && *s.End < *s.Start {
		return nil, reqErr("InvalidRequestParameter", "The scan range end is before its start.")
	}
	if q.ScanRange != nil && q.Input.CompressionType != "" && !strings.EqualFold(q.Input.CompressionType, "NONE") {
		return nil, reqErr("UnsupportedScanRangeInput", "Scan ranges cannot be used with compressed objects.")
	}
	if q.ScanRange != nil && q.Input.JSON != nil && !strings.EqualFold(q.Input.JSON.Type, "LINES") {
		return nil, reqErr("UnsupportedScanRangeInput", "Scan ranges need CSV or JSON LINES input.")
	}
	query, err := Parse(q.Expression)
	if err != nil {
		return nil, err
	}
	if q.Input.CSV != nil && len(query.From) > 0 {
		return nil, reqErr("InvalidTableAlias", "CSV input has no nested paths in FROM.")
	}
	q.query = query
	return &q, nil
}

// Range returns where in the object the query starts reading: 0 unless
// a scan range was given. Records that start inside the scan range are
// processed, so reading begins one byte early to see whether the first
// record starts exactly at the range's start; the last record may run
// past the range's end, so reading continues to the end of the object.
func (q *Request) Range(size int64) (start int64) {
	if s := q.scanStart(); s > 0 {
		return min(s-1, size)
	}
	return 0
}

func (q *Request) scanStart() int64 {
	if q.ScanRange == nil || q.ScanRange.Start == nil {
		return 0
	}
	return *q.ScanRange.Start
}

type counter struct {
	r io.Reader
	n int64
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// Run executes the query over src, which starts at byte offset start of
// the object (see Range), and writes the event stream to w. flush, if
// set, is called after every message. It returns an error only when
// nothing could be written; errors met while streaming are sent as error
// messages.
func (q *Request) Run(ctx context.Context, src io.Reader, start int64, w io.Writer, flush func()) error {
	ew := &Writer{w: w, flush: flush}
	scanned := &counter{r: src}
	in := io.Reader(scanned)
	switch strings.ToUpper(q.Input.CompressionType) {
	case "GZIP":
		gz, err := gzip.NewReader(in)
		if err != nil {
			return ew.Error("InvalidCompressionFormat", "The object is not valid GZIP data.")
		}
		in = gz
	case "BZIP2":
		in = bzip2.NewReader(in)
	}
	processed := &counter{r: in}
	out := &resultWriter{req: q, ew: ew}
	err := q.scan(ctx, processed, start, out, scanned)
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
	if q.RequestProgress != nil && q.RequestProgress.Enabled {
		ew.Progress(scanned.n, processed.n, out.returned)
	}
	ew.Stats(scanned.n, processed.n, out.returned)
	return ew.End()
}

// scan feeds records to out until the input, the scan range or the LIMIT
// ends.
func (q *Request) scan(ctx context.Context, in io.Reader, start int64, out *resultWriter, scanned *counter) error {
	end := int64(-1)
	if q.ScanRange != nil && q.ScanRange.End != nil {
		end = *q.ScanRange.End
	}
	return q.scanWith(ctx, out, func(handle func(record) (bool, error)) error {
		if q.Input.CSV != nil {
			return q.scanCSV(in, start, end, handle)
		}
		return q.scanJSON(in, start, end, handle)
	})
}

// scanWith runs the query over the records source produces.
func (q *Request) scanWith(ctx context.Context, out *resultWriter, source func(handle func(record) (bool, error)) error) error {
	qq := q.query
	if qq.Limit == 0 && !qq.aggregate {
		return nil
	}
	emitted := int64(0)
	lastPing := time.Now()
	handle := func(r record) (bool, error) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if time.Since(lastPing) > 20*time.Second {
			lastPing = time.Now()
			out.ew.Cont()
		}
		if qq.Where != nil {
			v, err := qq.Where.eval(r, qq)
			if err != nil {
				return false, err
			}
			t, err := truth(v)
			if err != nil {
				return false, err
			}
			if t != true {
				return true, nil
			}
		}
		if qq.aggregate {
			for _, it := range qq.Items {
				if err := accumulate(it.e, r, qq); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		if err := out.row(r); err != nil {
			return false, err
		}
		emitted++
		return qq.Limit < 0 || emitted < qq.Limit, nil
	}
	if err := source(handle); err != nil {
		return err
	}
	if qq.aggregate {
		return out.row(nil)
	}
	return nil
}

// skipPartial drops the bytes up to the first record boundary when a
// scan range starts in the middle of the object.
func skipPartial(br *bufio.Reader, skip bool, delim byte) (int64, error) {
	if !skip {
		return 0, nil
	}
	line, err := br.ReadSlice(delim)
	for err == bufio.ErrBufferFull {
		var more []byte
		more, err = br.ReadSlice(delim)
		line = append(line, more...)
	}
	if err != nil && err != io.EOF {
		return 0, err
	}
	return int64(len(line)), nil
}

type csvRecord struct {
	fields []string
	names  map[string]int // header name -> index
	folded map[string]int // lower-case header name -> index
}

func (c *csvRecord) column(st pathStep) any {
	if st.name == "" {
		if !st.star && st.index >= 0 && st.index < len(c.fields) {
			return c.fields[st.index]
		}
		return missing{}
	}
	if i, ok := c.names[st.name]; ok && i < len(c.fields) {
		return c.fields[i]
	}
	if !st.quote {
		if i, ok := c.folded[strings.ToLower(st.name)]; ok && i < len(c.fields) {
			return c.fields[i]
		}
	}
	if n, ok := strings.CutPrefix(st.name, "_"); ok {
		if i, err := strconv.Atoi(n); err == nil && i >= 1 && i <= len(c.fields) {
			return c.fields[i-1]
		}
	}
	return missing{}
}

func (c *csvRecord) whole() any {
	o := &object{}
	for i, f := range c.fields {
		o.set(c.name(i), f)
	}
	return o
}

func (c *csvRecord) name(i int) string {
	for n, j := range c.names {
		if j == i {
			return n
		}
	}
	return "_" + strconv.Itoa(i+1)
}

// replaceDelim turns a one-character record delimiter into newlines for
// encoding/csv.
type replaceDelim struct {
	r     io.Reader
	delim byte
}

func (d *replaceDelim) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	for i := range p[:n] {
		if p[i] == d.delim {
			p[i] = '\n'
		}
	}
	return n, err
}

func (q *Request) scanCSV(in io.Reader, start, end int64, handle func(record) (bool, error)) error {
	c := q.Input.CSV
	if rd := c.RecordDelimiter; len(rd) == 1 && rd != "\n" && rd != "\r" {
		in = &replaceDelim{r: in, delim: rd[0]}
	}
	br := bufio.NewReaderSize(in, 64<<10)
	skipped, err := skipPartial(br, q.scanStart() > 0, '\n')
	if err != nil {
		return err
	}
	cr := csv.NewReader(br)
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	cr.ReuseRecord = false
	if c.FieldDelimiter != "" {
		cr.Comma = []rune(c.FieldDelimiter)[0]
	}
	if c.Comments != "" {
		cr.Comment = []rune(c.Comments)[0]
	}
	header := strings.ToUpper(c.FileHeaderInfo)
	var names, folded map[string]int
	if (header == "USE" || header == "IGNORE") && q.scanStart() == 0 {
		h, err := cr.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return &Error{"CSVParsingError", err.Error()}
		}
		if header == "USE" {
			names, folded = map[string]int{}, map[string]int{}
			for i, n := range h {
				names[n] = i
				folded[strings.ToLower(n)] = i
			}
		}
	}
	for {
		// The offset of the record about to be read, for the scan range.
		recStart := start + skipped + cr.InputOffset()
		if end >= 0 && recStart > end {
			return nil
		}
		fields, err := cr.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return &Error{"CSVParsingError", err.Error()}
		}
		more, err := handle(&csvRecord{fields: fields, names: names, folded: folded})
		if err != nil || !more {
			return err
		}
	}
}

type jsonRecord struct{ v any }

func (j *jsonRecord) column(st pathStep) any { return step(j.v, st) }
func (j *jsonRecord) whole() any             { return j.v }

func (q *Request) scanJSON(in io.Reader, start, end int64, handle func(record) (bool, error)) error {
	br := bufio.NewReaderSize(in, 64<<10)
	skipped, err := skipPartial(br, q.scanStart() > 0, '\n')
	if err != nil {
		return err
	}
	dec := json.NewDecoder(br)
	dec.UseNumber()
	for {
		recStart := start + skipped + dec.InputOffset()
		if end >= 0 && recStart > end {
			return nil
		}
		v, err := decodeOrdered(dec)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return &Error{"JSONParsingError", err.Error()}
		}
		more := true
		err = expand(v, q.query.From, func(x any) error {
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

// expand walks a FROM path such as S3Object[*].items[*] and calls fn
// for every value it reaches.
func expand(v any, path []pathStep, fn func(any) error) error {
	if len(path) == 0 {
		return fn(v)
	}
	st := path[0]
	if st.star {
		arr, ok := v.([]any)
		if !ok {
			if _, isObj := v.(*object); isObj {
				return expand(v, path[1:], fn)
			}
			return nil
		}
		for _, x := range arr {
			if err := expand(x, path[1:], fn); err != nil {
				return err
			}
		}
		return nil
	}
	next := step(v, st)
	if _, ok := next.(missing); ok {
		return nil
	}
	return expand(next, path[1:], fn)
}

// decodeOrdered reads one JSON value, keeping object key order.
func decodeOrdered(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	return decodeValue(dec, t)
}

func decodeValue(dec *json.Decoder, t json.Token) (any, error) {
	switch x := t.(type) {
	case json.Delim:
		switch x {
		case '{':
			o := &object{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, ok := kt.(string)
				if !ok {
					return nil, errors.New("object key is not a string")
				}
				vt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeValue(dec, vt)
				if err != nil {
					return nil, err
				}
				o.set(k, v)
			}
			_, err := dec.Token() // }
			return o, err
		case '[':
			arr := []any{}
			for dec.More() {
				vt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeValue(dec, vt)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			_, err := dec.Token() // ]
			return arr, err
		}
		return nil, fmt.Errorf("unexpected %v", x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, nil
		}
		f, err := x.Float64()
		return f, err
	}
	return t, nil // string, bool, nil
}

// jsonValue encodes a value as JSON, keeping object key order.
func jsonValue(v any) ([]byte, error) {
	var b bytes.Buffer
	err := writeJSON(&b, v)
	return b.Bytes(), err
}

func writeJSON(b *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case *object:
		b.WriteByte('{')
		for i, k := range x.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			b.Write(kb)
			b.WriteByte(':')
			if err := writeJSON(b, x.vals[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeJSON(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case missing, nil:
		b.WriteString("null")
	case time.Time:
		kb, _ := json.Marshal(x.Format(time.RFC3339Nano))
		b.Write(kb)
	case float64:
		if x == float64(int64(x)) && x < 1e15 && x > -1e15 {
			b.WriteString(strconv.FormatFloat(x, 'f', 1, 64))
		} else {
			b.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
		}
	default:
		kb, err := json.Marshal(x)
		if err != nil {
			return err
		}
		b.Write(kb)
	}
	return nil
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// resultWriter formats rows and sends them in Records messages of about
// 64 KiB.
type resultWriter struct {
	req      *Request
	ew       *Writer
	buf      bytes.Buffer
	returned int64
}

func (o *resultWriter) row(r record) error {
	q := o.req.query
	type col struct {
		name string
		v    any
	}
	var cols []col
	if q.Star {
		switch w := r.whole().(type) {
		case *object:
			for _, k := range w.keys {
				cols = append(cols, col{k, w.vals[k]})
			}
		default:
			cols = append(cols, col{"_1", w})
		}
	} else {
		for i, it := range q.Items {
			v, err := it.e.eval(r, q)
			if err != nil {
				return err
			}
			name := it.alias
			if name == "" {
				name = "_" + strconv.Itoa(i+1)
				if ref, ok := it.e.(*refExpr); ok && o.req.Output.JSON != nil {
					if last := ref.path[len(ref.path)-1]; last.name != "" && !(len(ref.path) == 1 && strings.EqualFold(last.name, q.Alias)) {
						name = last.name
					}
				}
			}
			cols = append(cols, col{name, v})
		}
	}
	if c := o.req.Output.CSV; c != nil {
		delim := ","
		if c.FieldDelimiter != "" {
			delim = c.FieldDelimiter
		}
		quote := `"`
		if c.QuoteCharacter != "" {
			quote = c.QuoteCharacter
		}
		esc := quote
		if c.QuoteEscapeCharacter != "" {
			esc = c.QuoteEscapeCharacter
		}
		recDelim := "\n"
		if c.RecordDelimiter != "" {
			recDelim = c.RecordDelimiter
		}
		always := strings.EqualFold(c.QuoteFields, "ALWAYS")
		for i, cl := range cols {
			if i > 0 {
				o.buf.WriteString(delim)
			}
			if _, ok := cl.v.(missing); ok && q.Star {
				continue
			}
			s := text(cl.v)
			if always || strings.Contains(s, delim) || strings.Contains(s, quote) || strings.ContainsAny(s, "\r\n") || strings.Contains(s, recDelim) {
				s = quote + strings.ReplaceAll(s, quote, esc+quote) + quote
			}
			o.buf.WriteString(s)
		}
		o.buf.WriteString(recDelim)
	} else {
		obj := &object{}
		for _, cl := range cols {
			if _, ok := cl.v.(missing); ok {
				continue
			}
			obj.set(cl.name, cl.v)
		}
		if err := writeJSON(&o.buf, obj); err != nil {
			return err
		}
		d := "\n"
		if o.req.Output.JSON.RecordDelimiter != "" {
			d = o.req.Output.JSON.RecordDelimiter
		}
		o.buf.WriteString(d)
	}
	return o.flush(false)
}

func (o *resultWriter) flush(final bool) error {
	if o.buf.Len() == 0 || !final && o.buf.Len() < 64<<10 {
		return nil
	}
	o.returned += int64(o.buf.Len())
	err := o.ew.Records(o.buf.Bytes())
	o.buf.Reset()
	return err
}
