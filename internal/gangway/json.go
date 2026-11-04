package gangway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"unicode/utf8"
)

// maxLoggedPathBytes bounds how much of a rejected path reaches the log.
const maxLoggedPathBytes = 256

// maxPooledBuffer caps the scratch space a request may hand back, so a single
// large Docker response cannot pin MaxResponseBytes for the life of the pool.
const maxPooledBuffer = 64 << 10

// buffers holds the scratch space a request needs to read Docker's response and
// to build its own. A pooled buffer settles at the size the workload actually
// uses; a per-request decoder starts small and grows into garbage every time.
var buffers sync.Pool

func getBuffer() *bytes.Buffer {
	buf, ok := buffers.Get().(*bytes.Buffer)
	if !ok {
		return new(bytes.Buffer)
	}

	buf.Reset()

	return buf
}

func putBuffer(buf *bytes.Buffer) {
	if buf.Cap() <= maxPooledBuffer {
		buffers.Put(buf)
	}
}

// ErrResponseTooLarge reports that Docker sent more than the configured limit.
var ErrResponseTooLarge = errors.New("docker response exceeds configured limit")

// ErrUpstreamRead reports that the response body ended or failed before it was
// read to the end. It separates a daemon that went away mid-response from a
// response this proxy could not parse, which are the same error to a decoder
// and different faults to an operator.
var ErrUpstreamRead = errors.New("docker response could not be read")

// decodeJSON decodes exactly one JSON value from at most maxBytes of r. Reading
// past the limit is an error rather than a truncation, so an oversized response
// can never be accepted as a shorter valid one.
//
// hint is the length the response declared, or a non-positive number when it
// declared none. It sizes the read buffer and decides nothing else: a response
// over the limit is refused whatever it claimed, so the hint is ignored past
// that point, and a declared length that lies about being large costs no more
// than a response at the limit — which is what the process is sized for anyway.
func decodeJSON(r io.Reader, maxBytes, hint int64, dst any) error {
	buf := getBuffer()
	defer putBuffer(buf)
	return decodeJSONBuffer(r, maxBytes, hint, dst, buf)
}

// decodeJSONBuffer leaves the scratch buffer with its caller so an inspect can
// reuse it for the reply. Unmarshal copies the strings and map keys out of it.
func decodeJSONBuffer(r io.Reader, maxBytes, hint int64, dst any, buf *bytes.Buffer) error {
	buf.Reset()

	// Reserve the declared length once instead of repeatedly growing and
	// copying the body as it arrives. Grow is a no-op when the pooled buffer
	// is already big enough. This is only a sizing hint: the limited reader
	// below still checks the actual response length.
	if hint > 0 && hint <= maxBytes {
		buf.Grow(int(hint))
	}

	// One byte past the limit separates a response at the limit from one over
	// it without reading any more of an oversized body than that.
	if err := readBuffer(buf, io.LimitReader(r, maxBytes+1)); err != nil {
		return fmt.Errorf("%w: %w", ErrUpstreamRead, err)
	}

	if int64(buf.Len()) > maxBytes {
		return ErrResponseTooLarge
	}

	// Unmarshal rejects trailing content itself, so a second value in the
	// response fails here rather than being silently ignored.
	return json.Unmarshal(buf.Bytes(), dst)
}

// readBuffer fills the available capacity before growing. Buffer.ReadFrom
// reserves at least 512 bytes before every read, even when only a few bytes or
// EOF remain. Near a capacity boundary that can double a large response buffer
// just to finish reading it. A full buffer needs only a one-byte probe: grow
// only if the reader actually has more data.
func readBuffer(buf *bytes.Buffer, r io.Reader) error {
	if buf.Cap() == 0 {
		buf.Grow(bytes.MinRead)
	}
	var next []byte
	for {
		var err error
		if space := buf.AvailableBuffer(); cap(space) > 0 {
			var n int
			n, err = r.Read(space[:cap(space)])
			_, _ = buf.Write(space[:n])
		} else {
			if next == nil {
				next = make([]byte, 1)
			}
			var n int
			n, err = r.Read(next)
			_, _ = buf.Write(next[:n])
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// errorMessage is the only body shape the proxy emits for a failure, and the
// only field it relays from a Docker failure.
type errorMessage struct {
	Message string `json:"message"`
}

// The proxy's own failure messages are fixed strings, so they are encoded once
// at start-up: rejection is the one path whose rate an untrusted client sets.
var (
	bodyNotAllowed   = errorBody("request is not allowed")
	bodyBusy         = errorBody("proxy is busy")
	bodyRateLimited  = errorBody("docker API request rate exceeded")
	bodyTimedOut     = errorBody("docker daemon request timed out")
	bodyUnavailable  = errorBody("docker daemon is unavailable")
	bodyInvalid      = errorBody("invalid response from docker daemon")
	bodyUpstreamFail = errorBody("docker API request failed")
	bodyInternal     = errorBody("proxy failed to encode the response")
)

func errorBody(message string) []byte {
	var buf bytes.Buffer
	// A fixed string that cannot be encoded is a programming error, and one
	// that must not be discovered by serving a half-written response.
	if err := encodeJSON(&buf, errorMessage{Message: message}); err != nil {
		panic(err)
	}

	return buf.Bytes()
}

func encodeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)

	return encoder.Encode(value)
}

// writeError sends one of the pre-encoded failure bodies above.
func writeError(w http.ResponseWriter, status int, body []byte) {
	writeBody(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	buf := getBuffer()
	defer putBuffer(buf)
	writeJSONBuffer(w, status, value, buf)
}

func writeJSONBuffer(w http.ResponseWriter, status int, value any, buf *bytes.Buffer) {
	buf.Reset()

	if err := encodeJSON(buf, value); err != nil {
		// Encode marshals the whole value before it writes any of it, so a
		// failure here has put nothing in buf and nothing on the wire: the
		// status can still report that the response could not be produced, and
		// it carries the same body shape as every other failure rather than
		// being the one answer a client cannot parse the same way.
		writeError(w, http.StatusInternalServerError, bodyInternal)
		return
	}

	writeBody(w, status, buf.Bytes())
}

// writeBody sends an already-encoded body. Declaring its length keeps the
// response out of chunked framing, which net/http falls back to for anything
// past its own write buffer: a container carrying the usual Kubernetes
// annotations clears that in labels alone.
func writeBody(w http.ResponseWriter, status int, body []byte) {
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// pathForLog bounds an untrusted path without splitting a UTF-8 sequence.
func pathForLog(path string) string {
	if len(path) <= maxLoggedPathBytes {
		return path
	}

	cut := maxLoggedPathBytes
	for cut > 0 && !utf8.RuneStart(path[cut]) {
		cut--
	}

	return path[:cut] + "..."
}
