package gangway

import (
	"context"
	"errors"
	"io"
	stdlog "log"
	"log/slog"
	"syscall"
	"time"
)

// The HTTP transport uses the process's standard logger for unsolicited
// response bytes. Main owns process-wide logging, so replace that destination
// with a diagnostic that never copies those bytes and remains rate limited.
func redirectStandardLog(log *slog.Logger) {
	stdlog.SetOutput(&standardLogWriter{
		log:  log,
		warn: newBucket(1/upstreamWarnInterval.Seconds(), 1, time.Now()),
	})
}

type standardLogWriter struct {
	log  *slog.Logger
	warn *bucket
}

func (w *standardLogWriter) Write(p []byte) (int, error) {
	if w.warn.allow(time.Now()) {
		w.log.Warn("HTTP transport emitted a diagnostic; upstream bytes omitted")
	}
	return len(p), nil
}

var errUpstreamHTTP = errors.New("invalid HTTP response from docker daemon")

// HTTP parsing errors may quote status lines, headers or trailers verbatim.
// Keep useful failure categories, including OS errors, without logging text
// that the daemon supplied to the HTTP parser.
func upstreamErrorForLog(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrUpstreamRead):
		return ErrUpstreamRead
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case isTimeout(err):
		return context.DeadlineExceeded
	case errors.Is(err, io.ErrUnexpectedEOF):
		return io.ErrUnexpectedEOF
	case errors.Is(err, io.EOF):
		return io.EOF
	}

	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno
	}

	return errUpstreamHTTP
}
