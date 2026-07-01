package guestagent

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// wire is guestagent's private framing for the host<->guest control channel
// (DESIGN §8.7): length-prefixed JSON request/response over any io.ReadWriteCloser
// -- a net.Pipe in tests, a virtio-serial port in the guest. It is the guest
// link's only transport, so it stays unexported; the public surface is
// Client / Serve / Executor.

const maxFrame = 8 << 20 // 8 MiB cap so a corrupt length prefix can't allocate wildly

type request struct {
	ID      uint64          `json:"id"`
	Verb    string          `json:"verb"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type response struct {
	ID      uint64          `json:"id"`
	Error   string          `json:"error,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

func writeFrame(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return fmt.Errorf("guestagent: frame too large (%d bytes)", len(b))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func readFrame(r io.Reader, v any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > maxFrame {
		return fmt.Errorf("guestagent: frame too large (%d bytes)", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// conn is the host end: synchronous, serialized calls over the single stream
// (§8.7's lowest-common-denominator contract).
type conn struct {
	mu     sync.Mutex
	rw     io.ReadWriteCloser
	nextID uint64
}

func (c *conn) call(ctx context.Context, verb string, arg, reply any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var payload json.RawMessage
	if arg != nil {
		b, err := json.Marshal(arg)
		if err != nil {
			return err
		}
		payload = b
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := c.nextID
	if err := writeFrame(c.rw, request{ID: id, Verb: verb, Payload: payload}); err != nil {
		return err
	}
	var resp response
	if err := readFrame(c.rw, &resp); err != nil {
		return err
	}
	if resp.ID != id {
		return fmt.Errorf("guestagent: reply id %d != request id %d", resp.ID, id)
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	if reply != nil && len(resp.Payload) > 0 {
		return json.Unmarshal(resp.Payload, reply)
	}
	return nil
}

func (c *conn) close() error { return c.rw.Close() }

// serve is the guest end: read requests, dispatch to d, write responses, until
// the connection closes (returns nil on EOF) or ctx is done.
func serve(ctx context.Context, rw io.ReadWriteCloser, d dispatchFunc) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var req request
		if err := readFrame(rw, &req); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return err
		}
		resp := response{ID: req.ID}
		if result, herr := d(ctx, req.Verb, req.Payload); herr != nil {
			resp.Error = herr.Error()
		} else if result != nil {
			if b, merr := json.Marshal(result); merr != nil {
				resp.Error = merr.Error()
			} else {
				resp.Payload = b
			}
		}
		if err := writeFrame(rw, resp); err != nil {
			return err
		}
	}
}

// dispatchFunc handles one request verb and returns a result to marshal back.
type dispatchFunc func(ctx context.Context, verb string, payload json.RawMessage) (any, error)
