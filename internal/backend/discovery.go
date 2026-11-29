package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

const (
	discoveryMaxBytes = 1 << 20
	discoveryMaxLine  = 8 << 10
	discoveryTimeout  = 10 * time.Second
	mcpLogPrefix      = "Gopls MCP daemon: listening on "
	debugLogPrefix    = "debug server listening at http://localhost:"
)

// Endpoints contains independently observed listeners. MCP is a base URL;
// Debug is an address, never a substitute for MCP. These values establish
// neither process ownership nor protocol or analysis readiness.
type Endpoints struct {
	MCP   string `json:"mcp"`
	Debug string `json:"debug"`
}

// Discovery incrementally parses the supported release's owned startup logs.
// The caller must supply only the selected backend epoch's log stream, launch
// debug with -debug=127.0.0.1:0, and establish listener ownership independently.
// Stock's debug record reports only localhost and its port, not the bind host.
// Discovery retains at most one bounded incomplete line and no complete logs.
// The cumulative byte budget ends after both records arrive; later ordinary
// logs remain bounded per write and per line without a lifetime output limit.
// A parser is not reusable after backend restart or a terminal parser failure.
type Discovery struct {
	mu        sync.Mutex
	endpoints Endpoints
	partial   []byte
	total     int
	changed   chan struct{}
	failure   error
	closed    bool
	private   bool
	protected bool
}

// NewDiscovery selects an explicitly qualified startup-log dialect. Callers
// cannot widen support by editing the exported release description.
func NewDiscovery(release Release) (*Discovery, error) {
	supported, err := LookupRelease(release.Version)
	if err != nil {
		return nil, err
	}
	if supported != release {
		return nil, discoveryError(contract.CodeInvalidConfiguration, "modified release description")
	}
	return &Discovery{changed: make(chan struct{})}, nil
}

// Write consumes bounded complete LF or CRLF records. Conflicting or malformed
// listener records permanently invalidate prior snapshots. Repeating an
// identical record is harmless. Unknown log lines do not imply any readiness.
func (d *Discovery) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failure != nil {
		return 0, d.failure
	}
	if d.closed {
		return 0, contract.NewError(contract.CodeBackendFailure, contract.Identity{}, io.ErrClosedPipe)
	}
	startup := !d.completeLocked()
	budget := discoveryMaxBytes
	if startup {
		budget -= d.total
	}
	if len(p) > budget {
		return 0, d.failLocked(contract.CodeResourceExhausted, "startup log byte budget exceeded")
	}
	if startup {
		d.total += len(p)
	}
	consumed := 0
	for len(p) > 0 {
		newline := bytes.IndexByte(p, '\n')
		length := len(p)
		if newline >= 0 {
			length = newline
		}
		if length > discoveryMaxLine-len(d.partial) {
			return consumed, d.failLocked(contract.CodeResourceExhausted, "startup log line budget exceeded")
		}
		d.partial = append(d.partial, p[:length]...)
		consumed += length
		p = p[length:]
		if newline < 0 {
			break
		}
		consumed++
		p = p[1:]
		line := strings.TrimSuffix(string(d.partial), "\r")
		d.partial = d.partial[:0]
		if err := d.recordLocked(line); err != nil {
			return consumed, err
		}
	}
	return consumed, nil
}

// Snapshot returns the current complete pair without waiting. Callers should
// recheck it before using a previously observed address, since a later complete
// conflicting record invalidates the discovery. An open port is not readiness.
func (d *Discovery) Snapshot() (Endpoints, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshotLocked()
}

func (d *Discovery) snapshotLocked() (Endpoints, bool, error) {
	if d.failure != nil {
		return Endpoints{}, false, d.failure
	}
	ready := d.completeLocked()
	if !ready {
		return Endpoints{}, false, nil
	}
	return d.endpoints, true, nil
}

// Endpoints waits for both independent records, bounded by the caller's
// remaining deadline and a ten-second stage cap. The caller must pass the same
// startup context across discovery and protocol initialization to preserve its
// end-to-end budget. Cancellation takes precedence over a buffered success.
func (d *Discovery) Endpoints(ctx context.Context) (Endpoints, error) {
	ctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return Endpoints{}, discoveryContextError(err)
		}
		d.mu.Lock()
		endpoints, ready, err := d.snapshotLocked()
		changed := d.changed
		d.mu.Unlock()
		if cause := ctx.Err(); cause != nil {
			return Endpoints{}, discoveryContextError(cause)
		}
		if err != nil || ready {
			return endpoints, err
		}
		select {
		case <-ctx.Done():
			return Endpoints{}, discoveryContextError(ctx.Err())
		case <-changed:
		}
	}
}

// Close marks the owned log stream as ended. A truncated final record or an
// incomplete listener pair is an explicit failure; EOF never completes a line.
// Close is idempotent. It owns no process, connection, timer, or goroutine.
func (d *Discovery) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return d.failure
	}
	d.closed = true
	if d.failure != nil {
		return d.failure
	}
	if len(d.partial) > 0 {
		return d.failLocked(contract.CodeUnsupportedBackend, "startup log ended inside a record")
	}
	if !d.completeLocked() {
		return d.failLocked(contract.CodeBackendFailure, "backend log closed before endpoint discovery")
	}
	d.signalLocked()
	return nil
}

func (d *Discovery) recordLocked(line string) error {
	if d.private {
		return d.privateRecordLocked(line)
	}
	var target *string
	var address string
	switch {
	case strings.Contains(line, "Gopls MCP daemon: listening"):
		record, ok := discoveryRecord(line, "mcp.go", mcpLogPrefix)
		if !ok {
			return d.failLocked(contract.CodeUnsupportedBackend, "malformed MCP listener record")
		}
		endpoint, err := netip.ParseAddrPort(record)
		if err != nil || !endpoint.Addr().IsLoopback() || endpoint.Addr().Zone() != "" || endpoint.Port() == 0 {
			return d.failLocked(contract.CodeUnsupportedBackend, "invalid MCP listener address")
		}
		address, target = "http://"+endpoint.String(), &d.endpoints.MCP
	case strings.Contains(line, "debug server listening"):
		record, ok := discoveryRecord(line, "serve.go", debugLogPrefix)
		if !ok || !decimal(record) {
			return d.failLocked(contract.CodeUnsupportedBackend, "malformed debug listener record")
		}
		port, err := strconv.ParseUint(record, 10, 16)
		if err != nil || port == 0 {
			return d.failLocked(contract.CodeUnsupportedBackend, "invalid debug listener port")
		}
		address, target = net.JoinHostPort("127.0.0.1", strconv.FormatUint(port, 10)), &d.endpoints.Debug
	default:
		return nil
	}
	if *target != "" && *target != address {
		return d.failLocked(contract.CodeUnsupportedBackend, "ambiguous startup listener records")
	}
	*target = address
	if d.endpoints.MCP == "http://"+d.endpoints.Debug {
		return d.failLocked(contract.CodeUnsupportedBackend, "MCP and debug listeners are identical")
	}
	d.signalLocked()
	return nil
}

func (d *Discovery) completeLocked() bool {
	if d.private {
		return d.endpoints.MCP != "" && d.protected
	}
	return d.endpoints.MCP != "" && d.endpoints.Debug != ""
}

func (d *Discovery) privateRecordLocked(line string) error {
	if strings.Contains(line, "debug server listening") {
		return d.failLocked(contract.CodePermissionDenied, "private backend exposed debug listener")
	}
	if !strings.Contains(line, "GOPLSD_PRIVATE_MCP_V1") {
		return nil
	}
	record, ok := discoveryRecord(line, "mcp.go", "GOPLSD_PRIVATE_MCP_V1 ")
	if !ok {
		return d.failLocked(contract.CodeUnsupportedBackend, "invalid private readiness record")
	}
	var message struct {
		Address        string `json:"address"`
		Authentication string `json:"authentication"`
	}
	if err := json.Unmarshal([]byte(record), &message); err != nil || message.Authentication != "bearer-file-v1" {
		return d.failLocked(contract.CodeUnsupportedBackend, "invalid private transport capability")
	}
	address, err := netip.ParseAddrPort(message.Address)
	if err != nil || !address.Addr().IsLoopback() || address.Addr().Zone() != "" || address.Port() == 0 {
		return d.failLocked(contract.CodeUnsupportedBackend, "invalid private listener address")
	}
	endpoint := "http://" + address.String()
	if d.endpoints.MCP != "" && d.endpoints.MCP != endpoint {
		return d.failLocked(contract.CodeUnsupportedBackend, "conflicting private readiness")
	}
	d.endpoints.MCP, d.protected = endpoint, true
	d.signalLocked()
	return nil
}

// The pinned backend uses log.Lshortfile. Bare records are also accepted when
// an owner strips that source-location prefix before forwarding the stream.
func discoveryRecord(line, filename, prefix string) (string, bool) {
	if record, ok := strings.CutPrefix(line, prefix); ok {
		return record, true
	}
	rest, ok := strings.CutPrefix(line, filename+":")
	if !ok {
		return "", false
	}
	lineNumber, rest, ok := strings.Cut(rest, ": ")
	if !ok || !decimal(lineNumber) {
		return "", false
	}
	return strings.CutPrefix(rest, prefix)
}

func decimal(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func (d *Discovery) failLocked(code contract.Code, detail string) error {
	d.failure = discoveryError(code, detail)
	d.partial = nil
	d.signalLocked()
	return d.failure
}

func (d *Discovery) signalLocked() {
	close(d.changed)
	d.changed = make(chan struct{})
}

func discoveryError(code contract.Code, detail string) error {
	// detail is always a static operation description, never an input log line.
	return contract.NewError(code, contract.Identity{}, errors.New(detail))
}

func discoveryContextError(cause error) error {
	code := contract.CodeCancelled
	if errors.Is(cause, context.DeadlineExceeded) {
		code = contract.CodeTimeout
	}
	return contract.NewError(code, contract.Identity{}, cause)
}
