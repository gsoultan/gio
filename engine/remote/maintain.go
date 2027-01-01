package remote

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/internal/nodeauth"
)

// The paths of what keeps a cluster's blobs as they should be.
const (
	healPrefix     = "/_gio/v1/heal/"
	relayoutPrefix = "/_gio/v1/relayout/"
)

// silence is how long an engine may say nothing in the middle of a pass.
const silence = 10 * time.Minute

// HealReport says what a pass of the healer has found and done so far.
type HealReport struct {
	// Blobs is how many are in use.
	Blobs     int        `json:"blobs"`
	Copied    int        `json:"copied"`
	Rebuilt   int        `json:"rebuilt"`
	Removed   int        `json:"removed"`
	Collected int        `json:"collected"`
	Nodes     []HealNode `json:"nodes"`
	Done      bool       `json:"done"`
}

// HealNode is a node as a pass has found it. Blobs is how many of those in use
// it had something of.
type HealNode struct {
	ID    string `json:"id"`
	Down  bool   `json:"down"`
	Blobs int    `json:"blobs"`
}

type healLine struct {
	HealReport
	Blob  string `json:"blob"`
	Lost  bool   `json:"lost"`
	Error string `json:"error"`
}

func (c *Client) post(ctx context.Context, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, body)
	if err != nil {
		return nil, err
	}
	nodeauth.SignRequest(c.secret, req)
	resp, err := c.http.Do(req)
	if err == nil && resp.StatusCode != http.StatusOK {
		return nil, responseError(resp)
	}
	return resp, err
}

// Heal has a cluster's engine repair every blob. used calls a function with the
// id of each blob that is in use; others may be deleted if they were written
// before the given time. report is called about every second, and failed with
// every blob that could not be repaired: with [engine.ErrNotFound] if nothing is
// left of it.
func (c *Client) Heal(ctx context.Context, before time.Time, used func(func(engine.BlobID) error) error,
	report func(HealReport), failed func(engine.BlobID, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(silence, cancel)
	defer idle.Stop()
	path := healPrefix + strconv.FormatInt(before.Unix(), 10)
	body, pipe := io.Pipe()
	go func() {
		// The list is signed too: with half of it, the other half would be lost.
		mac := hmac.New(sha256.New, []byte(c.secret))
		io.WriteString(mac, path+"\n")
		w := bufio.NewWriterSize(pipe, 64<<10)
		sent := 0
		err := used(func(id engine.BlobID) error {
			if sent++; sent%4096 == 0 {
				idle.Reset(silence)
			}
			mac.Write(id[:])
			_, err := w.Write(id[:])
			return err
		})
		if err == nil {
			w.Write(mac.Sum(nil))
			err = w.Flush()
		}
		pipe.CloseWithError(err)
	}()
	resp, err := c.post(ctx, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	for lines := json.NewDecoder(resp.Body); ; {
		var line healLine
		if err := lines.Decode(&line); err != nil {
			return fmt.Errorf("remote engine: healing ended early: %w", err)
		}
		idle.Reset(silence)
		switch {
		case line.Blob != "":
			id, err := engine.ParseBlobID(line.Blob)
			if err != nil {
				return err
			}
			if line.Lost {
				failed(id, engine.ErrNotFound)
			} else {
				failed(id, errors.New(line.Error))
			}
		case line.Error != "":
			return errors.New("remote engine: healing: " + line.Error)
		default:
			report(line.HealReport)
			if line.Done {
				return nil
			}
		}
	}
}

// Relayout has a cluster's engine store a blob once more, under a new id, if its
// layout is not the one that a new blob gets. It says whether it was.
func (c *Client) Relayout(ctx context.Context, id engine.BlobID) (to engine.BlobID, moved bool, err error) {
	resp, err := c.post(ctx, relayoutPrefix+id.String(), nil)
	if err != nil {
		return to, false, err
	}
	defer resp.Body.Close()
	var line healLine
	if err := json.NewDecoder(resp.Body).Decode(&line); err != nil {
		return to, false, fmt.Errorf("remote engine: changing the layout: %w", err)
	}
	if line.Error != "" {
		return to, false, errors.New("remote engine: changing the layout: " + line.Error)
	}
	if line.Blob == "" {
		return to, false, nil
	}
	to, err = engine.ParseBlobID(line.Blob)
	return to, err == nil, err
}
