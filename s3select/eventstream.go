package s3select

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
)

// The AWS event stream framing (application/vnd.amazon.eventstream):
//
//	total length (4) | headers length (4) | prelude CRC (4) |
//	headers | payload | message CRC (4)
//
// with big-endian lengths and CRC32 (IEEE) checksums. Each header is a
// one-byte name length, the name, a type byte (7 = string), a two-byte
// value length and the value.

type header struct{ name, value string }

func encodeMessage(headers []header, payload []byte) []byte {
	var hb bytes.Buffer
	for _, h := range headers {
		hb.WriteByte(byte(len(h.name)))
		hb.WriteString(h.name)
		hb.WriteByte(7)
		binary.Write(&hb, binary.BigEndian, uint16(len(h.value)))
		hb.WriteString(h.value)
	}
	total := 12 + hb.Len() + len(payload) + 4
	msg := make([]byte, 0, total)
	msg = binary.BigEndian.AppendUint32(msg, uint32(total))
	msg = binary.BigEndian.AppendUint32(msg, uint32(hb.Len()))
	msg = binary.BigEndian.AppendUint32(msg, crc32.ChecksumIEEE(msg[:8]))
	msg = append(msg, hb.Bytes()...)
	msg = append(msg, payload...)
	return binary.BigEndian.AppendUint32(msg, crc32.ChecksumIEEE(msg))
}

func eventHeaders(event, contentType string) []header {
	h := []header{{":event-type", event}}
	if contentType != "" {
		h = append(h, header{":content-type", contentType})
	}
	return append(h, header{":message-type", "event"})
}

// Writer writes select results as an event stream.
type Writer struct {
	w     io.Writer
	flush func()
	err   error
}

func (e *Writer) send(headers []header, payload []byte) error {
	if e.err != nil {
		return e.err
	}
	_, e.err = e.w.Write(encodeMessage(headers, payload))
	if e.err == nil && e.flush != nil {
		e.flush()
	}
	return e.err
}

// Records sends a chunk of result rows.
func (e *Writer) Records(b []byte) error {
	return e.send(eventHeaders("Records", "application/octet-stream"), b)
}

// Stats sends the final statistics.
func (e *Writer) Stats(scanned, processed, returned int64) error {
	return e.send(eventHeaders("Stats", "text/xml"), statsXML("Stats", scanned, processed, returned))
}

// Progress sends a progress report.
func (e *Writer) Progress(scanned, processed, returned int64) error {
	return e.send(eventHeaders("Progress", "text/xml"), statsXML("Progress", scanned, processed, returned))
}

// Cont keeps the connection alive during a long scan.
func (e *Writer) Cont() error { return e.send(eventHeaders("Cont", ""), nil) }

// End marks the end of the results.
func (e *Writer) End() error { return e.send(eventHeaders("End", ""), nil) }

// Error ends the stream with an error.
func (e *Writer) Error(code, message string) error {
	return e.send([]header{{":error-code", code}, {":error-message", message}, {":message-type", "error"}}, nil)
}

func statsXML(tag string, scanned, processed, returned int64) []byte {
	var b bytes.Buffer
	b.WriteString("<" + tag + " xmlns=\"\">")
	b.WriteString("<BytesScanned>" + itoa(scanned) + "</BytesScanned>")
	b.WriteString("<BytesProcessed>" + itoa(processed) + "</BytesProcessed>")
	b.WriteString("<BytesReturned>" + itoa(returned) + "</BytesReturned>")
	b.WriteString("</" + tag + ">")
	return b.Bytes()
}
