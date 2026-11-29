package backend

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func newTestDiscovery(t *testing.T) *Discovery {
	t.Helper()
	c := qt.New(t)
	release, err := LookupRelease("v0.24.0")
	c.Assert(err, qt.IsNil)
	discovery, err := NewDiscovery(release)
	c.Assert(err, qt.IsNil)
	return discovery
}

func discoveryFixture(t *testing.T, name string) string {
	t.Helper()
	// #nosec G304 -- name is one of this package's test-owned fixture filenames.
	data, err := os.ReadFile(filepath.Join("testdata", "v0.24.0", name))
	qt.New(t).Assert(err, qt.IsNil)
	return string(data)
}

func assertDiscoveryCode(t *testing.T, err error, code contract.Code) {
	t.Helper()
	c := qt.New(t)
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, code)
}

func TestDiscoveryReleaseFixtures(t *testing.T) {
	t.Parallel()
	for _, release := range SupportedReleases() {
		t.Run(release.Version, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			data, err := os.ReadFile(filepath.Join("testdata", release.Version, "startup-valid.log"))
			c.Assert(err, qt.IsNil)
			discovery, err := NewDiscovery(release)
			c.Assert(err, qt.IsNil)
			n, err := discovery.Write(data)
			c.Assert(err, qt.IsNil)
			c.Assert(n, qt.Equals, len(data))
			endpoints, err := discovery.Endpoints(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(endpoints, qt.Equals, Endpoints{MCP: "http://127.0.0.1:43127", Debug: "127.0.0.1:39219"})
			c.Assert(discovery.Close(), qt.IsNil)
			c.Assert(discovery.Close(), qt.IsNil)
		})
	}
}

func TestDiscoveryCompleteRecords(t *testing.T) {
	t.Parallel()
	fixture := discoveryFixture(t, "startup-valid.log")
	tests := []struct {
		name  string
		input string
		mcp   string
	}{
		{name: "LF", input: fixture, mcp: "http://127.0.0.1:43127"},
		{name: "CRLF", input: strings.ReplaceAll(fixture, "\n", "\r\n"), mcp: "http://127.0.0.1:43127"},
		{name: "duplicates", input: fixture + fixture, mcp: "http://127.0.0.1:43127"},
		{name: "bare and reversed", input: "Gopls MCP daemon: listening on 127.0.0.1:43127\ndebug server listening at http://localhost:39219\n", mcp: "http://127.0.0.1:43127"},
		{name: "IPv6 MCP", input: strings.ReplaceAll(fixture, "127.0.0.1:43127", "[::1]:43127"), mcp: "http://[::1]:43127"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			discovery := newTestDiscovery(t)
			for index := range len(test.input) {
				n, err := discovery.Write([]byte(test.input[index : index+1]))
				c.Assert(err, qt.IsNil)
				c.Assert(n, qt.Equals, 1)
			}
			endpoints, err := discovery.Endpoints(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(endpoints.MCP, qt.Equals, test.mcp)
			c.Assert(endpoints.Debug, qt.Equals, "127.0.0.1:39219")
		})
	}
}

func TestDiscoveryRejectsAmbiguousAndMalformedRecords(t *testing.T) {
	t.Parallel()
	const validDebug = "debug server listening at http://localhost:39219\n"
	tests := []struct {
		name  string
		input string
	}{
		{name: "ambiguous fixture", input: discoveryFixture(t, "startup-ambiguous.log")},
		{name: "ambiguous debug", input: validDebug + "debug server listening at http://localhost:39220\n"},
		{name: "same listeners", input: validDebug + mcpLogPrefix + "127.0.0.1:39219\n"},
		{name: "empty MCP", input: mcpLogPrefix + "\n"},
		{name: "nonloopback MCP", input: mcpLogPrefix + "192.0.2.1:43127\n"},
		{name: "MCP hostname", input: mcpLogPrefix + "localhost:43127\n"},
		{name: "zero MCP port", input: mcpLogPrefix + "127.0.0.1:0\n"},
		{name: "oversize MCP port", input: mcpLogPrefix + "127.0.0.1:65536\n"},
		{name: "MCP userinfo", input: mcpLogPrefix + "secret:password@127.0.0.1:43127\n"},
		{name: "MCP query", input: mcpLogPrefix + "127.0.0.1:43127?token=secret\n"},
		{name: "MCP fragment", input: mcpLogPrefix + "127.0.0.1:43127#secret\n"},
		{name: "MCP suffix", input: mcpLogPrefix + "127.0.0.1:43127 extra\n"},
		{name: "MCP IPv6 zone", input: mcpLogPrefix + "[::1%secret]:43127\n"},
		{name: "MCP unknown prefix", input: "private/secret " + mcpLogPrefix + "127.0.0.1:43127\n"},
		{name: "MCP changed record", input: "Gopls MCP daemon: listening at 127.0.0.1:43127\n"},
		{name: "empty debug", input: debugLogPrefix + "\n"},
		{name: "zero debug port", input: debugLogPrefix + "0\n"},
		{name: "oversize debug port", input: debugLogPrefix + "65536\n"},
		{name: "debug query", input: debugLogPrefix + "39219?token=secret\n"},
		{name: "nonloopback debug", input: "debug server listening at http://192.0.2.1:39219\n"},
		{name: "invalid source line", input: "mcp.go:secret: " + mcpLogPrefix + "127.0.0.1:43127\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			discovery := newTestDiscovery(t)
			_, err := discovery.Write([]byte(test.input))
			assertDiscoveryCode(t, err, contract.CodeUnsupportedBackend)
			c.Assert(err.Error(), qt.Not(qt.Contains), "secret")
			wire, marshalErr := json.Marshal(err)
			c.Assert(marshalErr, qt.IsNil)
			c.Assert(string(wire), qt.Not(qt.Contains), "secret")
			endpoints, ready, err := discovery.Snapshot()
			assertDiscoveryCode(t, err, contract.CodeUnsupportedBackend)
			c.Assert(ready, qt.IsFalse)
			c.Assert(endpoints, qt.Equals, Endpoints{})
			_, err = discovery.Endpoints(t.Context())
			assertDiscoveryCode(t, err, contract.CodeUnsupportedBackend)
		})
	}
}

func TestDiscoveryLaterConflictInvalidatesSnapshot(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	discovery := newTestDiscovery(t)
	_, err := discovery.Write([]byte(discoveryFixture(t, "startup-valid.log")))
	c.Assert(err, qt.IsNil)
	_, ready, err := discovery.Snapshot()
	c.Assert(err, qt.IsNil)
	c.Assert(ready, qt.IsTrue)
	_, err = discovery.Write([]byte(mcpLogPrefix + "127.0.0.1:53127\n"))
	assertDiscoveryCode(t, err, contract.CodeUnsupportedBackend)
	_, ready, err = discovery.Snapshot()
	assertDiscoveryCode(t, err, contract.CodeUnsupportedBackend)
	c.Assert(ready, qt.IsFalse)
}

func TestDiscoveryTruncatedAndMissingRecords(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		code  contract.Code
	}{
		{name: "truncated MCP", input: "debug server listening at http://localhost:39219\n" + mcpLogPrefix + "127.0.0.1:431", code: contract.CodeUnsupportedBackend},
		{name: "truncated CRLF", input: "debug server listening at http://localhost:39219\n" + mcpLogPrefix + "127.0.0.1:43127\r", code: contract.CodeUnsupportedBackend},
		{name: "debug only", input: "debug server listening at http://localhost:39219\n", code: contract.CodeBackendFailure},
		{name: "MCP only", input: mcpLogPrefix + "127.0.0.1:43127\n", code: contract.CodeBackendFailure},
		{name: "empty", code: contract.CodeBackendFailure},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			discovery := newTestDiscovery(t)
			_, err := discovery.Write([]byte(test.input))
			c.Assert(err, qt.IsNil)
			_, ready, err := discovery.Snapshot()
			c.Assert(err, qt.IsNil)
			c.Assert(ready, qt.IsFalse)
			assertDiscoveryCode(t, discovery.Close(), test.code)
			_, err = discovery.Endpoints(t.Context())
			assertDiscoveryCode(t, err, test.code)
		})
	}
}

func TestDiscoveryWaitCancellationAndDeadline(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		ready   bool
		cancel  bool
		timeout time.Duration
		code    contract.Code
		cause   error
	}{
		{name: "cancel before records", cancel: true, code: contract.CodeCancelled, cause: context.Canceled},
		{name: "cancel before ready result", ready: true, cancel: true, code: contract.CodeCancelled, cause: context.Canceled},
		{name: "caller deadline", timeout: time.Second, code: contract.CodeTimeout, cause: context.DeadlineExceeded},
		{name: "stage cap", code: contract.CodeTimeout, cause: context.DeadlineExceeded},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				discovery := newTestDiscovery(t)
				if test.ready {
					_, err := discovery.Write([]byte(discoveryFixture(t, "startup-valid.log")))
					c.Assert(err, qt.IsNil)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if test.cancel {
					cancel()
				}
				if test.timeout > 0 {
					var cancelTimeout context.CancelFunc
					ctx, cancelTimeout = context.WithTimeout(ctx, test.timeout)
					defer cancelTimeout()
				}
				start := time.Now()
				_, err := discovery.Endpoints(ctx)
				assertDiscoveryCode(t, err, test.code)
				c.Assert(err, qt.ErrorIs, test.cause)
				elapsed := discoveryTimeout
				if test.cancel {
					elapsed = 0
				} else if test.timeout > 0 {
					elapsed = test.timeout
				}
				c.Assert(time.Since(start), qt.Equals, elapsed)
			})
		})
	}
}

func TestDiscoveryWaitConcurrentWriter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		discovery := newTestDiscovery(t)
		result := make(chan Endpoints, 1)
		failed := make(chan error, 1)
		go func() {
			endpoints, err := discovery.Endpoints(t.Context())
			result <- endpoints
			failed <- err
		}()
		synctest.Wait()
		_, err := discovery.Write([]byte("debug server listening at http://localhost:39219\n" + mcpLogPrefix + "127.0.0.1:431"))
		c.Assert(err, qt.IsNil)
		synctest.Wait()
		c.Assert(result, qt.HasLen, 0)
		_, err = discovery.Write([]byte("27\n"))
		c.Assert(err, qt.IsNil)
		synctest.Wait()
		c.Assert(<-failed, qt.IsNil)
		c.Assert(<-result, qt.Equals, Endpoints{MCP: "http://127.0.0.1:43127", Debug: "127.0.0.1:39219"})
	})
}

func TestDiscoveryWaitTermination(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		cancel bool
		code   contract.Code
	}{
		{name: "cancel blocked wait", cancel: true, code: contract.CodeCancelled},
		{name: "close incomplete stream", code: contract.CodeBackendFailure},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				discovery := newTestDiscovery(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan error, 1)
				go func() {
					_, err := discovery.Endpoints(ctx)
					result <- err
				}()
				synctest.Wait()
				if test.cancel {
					cancel()
				} else {
					assertDiscoveryCode(t, discovery.Close(), test.code)
				}
				synctest.Wait()
				c.Assert(result, qt.HasLen, 1)
				assertDiscoveryCode(t, <-result, test.code)
			})
		})
	}
}

func TestDiscoveryResourceBounds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		data []string
	}{
		{name: "partial line", data: []string{strings.Repeat("x", discoveryMaxLine), "x"}},
		{name: "complete line", data: []string{strings.Repeat("x", discoveryMaxLine+1) + "\n"}},
		{name: "cumulative bytes", data: []string{strings.Repeat("x\n", discoveryMaxBytes/2), "x\n"}},
		{name: "single write", data: []string{strings.Repeat("x\n", discoveryMaxBytes/2+1)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			discovery := newTestDiscovery(t)
			var lastErr error
			for _, data := range test.data {
				_, lastErr = discovery.Write([]byte(data))
			}
			assertDiscoveryCode(t, lastErr, contract.CodeResourceExhausted)
			_, ready, err := discovery.Snapshot()
			assertDiscoveryCode(t, err, contract.CodeResourceExhausted)
			c.Assert(ready, qt.IsFalse)
		})
	}
}

func TestDiscoveryOngoingLogsAndClose(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	discovery := newTestDiscovery(t)
	_, err := discovery.Write([]byte(discoveryFixture(t, "startup-valid.log")))
	c.Assert(err, qt.IsNil)
	chunk := []byte(strings.Repeat("ordinary log\n", discoveryMaxBytes/len("ordinary log\n")))
	for range 3 {
		n, err := discovery.Write(chunk)
		c.Assert(err, qt.IsNil)
		c.Assert(n, qt.Equals, len(chunk))
	}
	_, ready, err := discovery.Snapshot()
	c.Assert(err, qt.IsNil)
	c.Assert(ready, qt.IsTrue)
	c.Assert(discovery.Close(), qt.IsNil)
	_, err = discovery.Write([]byte("another log\n"))
	assertDiscoveryCode(t, err, contract.CodeBackendFailure)
	c.Assert(err, qt.ErrorIs, io.ErrClosedPipe)
}

func TestDiscoveryRejectsUnqualifiedRelease(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	for _, version := range []string{"", "v0.25.0"} {
		_, err := NewDiscovery(Release{Version: version})
		assertDiscoveryCode(t, err, contract.CodeUnsupportedBackend)
	}
	release, err := LookupRelease("v0.24.0")
	c.Assert(err, qt.IsNil)
	release.MCPServerName = "arbitrary"
	_, err = NewDiscovery(release)
	assertDiscoveryCode(t, err, contract.CodeInvalidConfiguration)
}
