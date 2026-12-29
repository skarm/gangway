package gangway

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// Readers may return the final bytes with EOF, or report EOF on a later read.
// Network reads may also stop anywhere, including just before a buffer fills.
type fragmentedReader struct {
	data     []byte
	step     int
	finalErr error
	withData bool
	read     int
}

func (r *fragmentedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.finalErr
	}
	n := copy(p, r.data[:min(len(r.data), r.step)])
	r.data = r.data[n:]
	r.read += n
	if len(r.data) == 0 && r.withData {
		return n, r.finalErr
	}
	return n, nil
}

func TestDecodeJSONFragmentedReaders(t *testing.T) {
	for _, size := range []int{511, 512, 513, 65535, 65536, 65537, 1 << 20} {
		const head, tail = `{"Id":"i","ignored":"`, `"}`
		body := []byte(head + strings.Repeat("x", size-len(head)-len(tail)) + tail)
		for _, step := range []int{1, 511, 4096, size} {
			for _, withData := range []bool{false, true} {
				t.Run(fmt.Sprintf("size%d/step%d/eofWithData%t", size, step, withData), func(t *testing.T) {
					for _, hint := range []int64{-1, int64(size - 1), int64(size), int64(size + 1)} {
						r := &fragmentedReader{data: body, step: step, finalErr: io.EOF, withData: withData}
						var decoded imageInspect
						if err := decodeJSON(r, int64(size), hint, &decoded); err != nil {
							t.Fatalf("hint %d: %v", hint, err)
						}
						if decoded.ID != "i" || r.read != size {
							t.Fatalf("hint %d: decoded ID %q, read %d of %d bytes", hint, decoded.ID, r.read, size)
						}
					}
				})
			}
		}
	}
}

func TestDecodeJSONReadFailureAndLimit(t *testing.T) {
	for _, withData := range []bool{false, true} {
		r := &fragmentedReader{data: []byte(`{"Id":"i"}`), step: 512, finalErr: io.ErrUnexpectedEOF, withData: withData}
		var decoded imageInspect
		err := decodeJSON(r, 512, 512, &decoded)
		if !errors.Is(err, ErrUpstreamRead) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("EOF with data %t: read failure lost: %v", withData, err)
		}
	}
	for _, hint := range []int64{-1, 511, 512, 513, 1 << 30} {
		r := &fragmentedReader{data: bytes.Repeat([]byte(" "), 4096), step: 511, finalErr: io.EOF}
		var decoded imageInspect
		if err := decodeJSON(r, 512, hint, &decoded); !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("hint %d: got %v, want oversized response", hint, err)
		}
		if r.read != 513 {
			t.Fatalf("hint %d: read %d bytes, want limit + 1", hint, r.read)
		}
	}
}

func FuzzReadBuffer(f *testing.F) {
	f.Add([]byte{}, uint16(1), false)
	f.Add(bytes.Repeat([]byte("x"), 513), uint16(511), true)
	f.Add(bytes.Repeat([]byte("y"), 65536), uint16(4095), false)
	f.Fuzz(func(t *testing.T, data []byte, step uint16, withData bool) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		r := &fragmentedReader{data: data, step: int(step)%4096 + 1, finalErr: io.EOF, withData: withData}
		var buf bytes.Buffer
		if err := readBuffer(&buf, r); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(buf.Bytes(), data) || r.read != len(data) {
			t.Fatalf("buffering changed the input: read %d of %d bytes", r.read, len(data))
		}
	})
}

// Both inspect handlers may reuse the input buffer before writing the reply.
// Overwrite it directly so the test never depends on sync.Pool returning it.
func TestDecodedValuesOutliveTheBufferTheyCameFrom(t *testing.T) {
	var buf bytes.Buffer
	decode := func(body string, dst any) {
		t.Helper()
		size := int64(len(body))
		if err := decodeJSONBuffer(strings.NewReader(body), size, size, dst, &buf); err != nil {
			t.Fatal(err)
		}
		clear(buf.Bytes())
	}

	var container containerInspect
	decode(`{"Config":{"Image":"app","Labels":{"team":"infra"}}}`, &container)
	if c := container.Config; c == nil || c.Image != "app" || c.Labels["team"] != "infra" {
		t.Fatalf("container fields after buffer reuse = %+v", c)
	}

	var image imageInspect
	decode(`{"Id":"id","RepoDigests":["app@digest"]}`, &image)
	if image.ID != "id" || len(image.RepoDigests) != 1 || image.RepoDigests[0] != "app@digest" {
		t.Fatalf("image fields after buffer reuse = %+v", image)
	}
}
