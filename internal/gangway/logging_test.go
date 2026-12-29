package gangway_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/skarm/gangway/internal/gangway"
)

// Main owns process-wide logging. Exercise it in a child so net/http's default
// logger and stdout/stderr are the ones used by the real command.
func TestCommandProcess(t *testing.T) {
	if os.Getenv("GANGWAY_TEST_COMMAND_PROCESS") != "1" {
		t.Skip("command subprocess helper")
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Exit(gangway.Main(os.Args[i+1:], os.Stdout, os.Stderr))
		}
	}
	t.Fatal("command arguments missing")
}

func TestCommandKeepsMalformedDockerBytesOutOfLogs(t *testing.T) {
	const secret = "GANGWAY_TEST_UPSTREAM_SECRET"
	const body = `{"Id":"sha256:abc"}`
	for name, wire := range map[string]string{
		"unsolicited bytes": "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n" + secret,
		"status line":       secret + "\r\n\r\n",
		"response header":   "HTTP/1.1 200 OK\r\n" + secret + "\r\n\r\n",
		"response trailer":  fmt.Sprintf("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X-Test\r\n\r\n%x\r\n%s\r\n0\r\n%s\r\n\r\n", len(body), body, secret),
	} {
		t.Run(name, func(t *testing.T) {
			upstreamClosed := make(chan struct{})
			socket := startDocker(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, response, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer close(upstreamClosed)
				defer closeForTest(t, conn)
				if _, err := response.WriteString(wire); err != nil {
					t.Error(err)
				}
				if err := response.Flush(); err != nil {
					t.Error(err)
				}
				_ = conn.SetReadDeadline(time.Now().Add(awaitTimeout))
				if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
					t.Errorf("malformed upstream connection was not closed: %v", err)
				}
			}))

			listen := filepath.Join(socketDir(t), "proxy.sock")
			cmd := exec.Command(os.Args[0], "-test.run=^TestCommandProcess$", "--",
				"--listen-socket="+listen, "--docker-socket="+socket)
			cmd.Env = append(os.Environ(), "GANGWAY_TEST_COMMAND_PROCESS=1")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			waited := false
			t.Cleanup(func() {
				if !waited {
					_ = cmd.Process.Kill()
					_ = awaitError(t, done, "command cleanup")
				}
			})

			deadline := time.NewTimer(awaitTimeout)
			defer deadline.Stop()
			for {
				conn, err := net.DialTimeout("unix", listen, 10*time.Millisecond)
				if err == nil {
					_ = conn.Close()
					break
				}
				select {
				case err := <-done:
					waited = true
					t.Fatalf("command stopped before startup: %v", err)
				case <-deadline.C:
					t.Fatal("command startup timed out")
				case <-time.After(time.Millisecond):
				}
			}

			resp, err := unixClient(t, listen).Get("http://docker/v1.55/images/app/json")
			if err != nil {
				t.Fatal(err)
			}
			_, readErr := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if readErr != nil || resp.StatusCode != http.StatusBadGateway {
				t.Errorf("malformed response: status = %d, read error = %v", resp.StatusCode, readErr)
			}
			awaitSignal(t, upstreamClosed, "malformed upstream rejection")
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if err := awaitError(t, done, "command shutdown"); err != nil {
				waited = true
				t.Fatal(err)
			}
			waited = true
			if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
				t.Error("Docker response bytes reached stdout or stderr")
			}
			if !strings.Contains(stdout.String(), "gangway started") || !strings.Contains(stdout.String(), "gangway stopped") {
				t.Error("command lifecycle diagnostics were lost")
			}
			if !strings.Contains(stdout.String(), `"level":"WARN"`) && !strings.Contains(stdout.String(), `"level":"ERROR"`) {
				t.Error("upstream fault diagnostics were lost")
			}
			decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
			for {
				var record map[string]any
				if err := decoder.Decode(&record); err != nil {
					if err != io.EOF {
						t.Errorf("stdout contains a non-JSON diagnostic: %v", err)
					}
					break
				}
			}
		})
	}
}
