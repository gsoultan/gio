// Package cutoff keeps a source that broke apart from one that ended.
//
// io.ReadFull returns io.ErrUnexpectedEOF when its source ends part of the
// way through the buffer, which for a last, short block is normal. An HTTP
// body whose connection was cut returns the very same value. Code that reads
// blocks with io.ReadFull would take a cut upload for a complete one.
package cutoff

import (
	"fmt"
	"io"
)

type reader struct{ r io.Reader }

// Reader returns r with its own io.ErrUnexpectedEOF wrapped, so that
// errors.Is still finds it but it no longer equals the one io.ReadFull
// makes.
func Reader(r io.Reader) io.Reader { return reader{r} }

func (c reader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err == io.ErrUnexpectedEOF {
		err = fmt.Errorf("the source was cut off: %w", err)
	}
	return n, err
}
