package backend

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

// This fake is only the caller-owned framing boundary. Version qualification
// has its own fixtures and real-binary gate; the adapter still verifies actual
// on-disk file identity on every handshake in these tests.
func adapterFixture(t *testing.T, release Release, epoch uint64) *Adapter {
	t.Helper()
	c := qt.New(t)
	path := filepath.Join(t.TempDir(), "backend")
	data := []byte("owned protocol-test executable identity")
	c.Assert(os.WriteFile(path, data, 0o600), qt.IsNil)
	info, err := os.Stat(path)
	c.Assert(err, qt.IsNil)
	executable := &Executable{path: path, release: release, digest: sha256.Sum256(data), file: info}
	adapter, err := New(epoch, executable)
	c.Assert(err, qt.IsNil)
	t.Cleanup(adapter.Retire)
	c.Assert(adapter.ProcessStarted(), qt.IsNil)
	_, err = adapter.StartupLog().Write([]byte("mcp.go:71: Gopls MCP daemon: listening on 127.0.0.1:55501\nserve.go:131: debug server listening at http://localhost:55502\n"))
	c.Assert(err, qt.IsNil)
	return adapter
}

type keeperFixture struct {
	handshake  json.RawMessage
	initialize json.RawMessage
	callError  error
	hook       func(context.Context, string) error
	methods    []string
}

func newKeeperFixture(t *testing.T, adapter *Adapter, sessionID string) *keeperFixture {
	t.Helper()
	c := qt.New(t)
	dir := filepath.Join("testdata", adapter.executable.Release().Version)
	// #nosec G304 -- The version comes from the fixed compatibility matrix, and the filename is a literal checked-in fixture.
	data, err := os.ReadFile(filepath.Join(dir, "handshake.json"))
	c.Assert(err, qt.IsNil)
	var handshake map[string]any
	c.Assert(json.Unmarshal(data, &handshake), qt.IsNil)
	handshake["goplsPath"], handshake["sessionID"] = adapter.executable.Path(), sessionID
	data, err = json.Marshal(handshake)
	c.Assert(err, qt.IsNil)
	// #nosec G304 -- The version comes from the fixed compatibility matrix, and the filename is a literal checked-in fixture.
	initialized, err := os.ReadFile(filepath.Join(dir, "lsp-initialize.json"))
	c.Assert(err, qt.IsNil)
	return &keeperFixture{handshake: data, initialize: initialized}
}

func (k *keeperFixture) Call(ctx context.Context, method string, _, result any) error {
	k.methods = append(k.methods, method)
	if k.hook != nil {
		if err := k.hook(ctx, method); err != nil {
			return err
		}
	}
	if k.callError != nil {
		return k.callError
	}
	var data []byte
	switch method {
	case "gopls/handshake":
		data = k.handshake
	case "initialize":
		data = k.initialize
	default:
		return errors.New("unexpected fixture method")
	}
	return json.Unmarshal(data, result)
}

func (k *keeperFixture) Notify(ctx context.Context, method string, _ any) error {
	k.methods = append(k.methods, method)
	if k.hook != nil {
		return k.hook(ctx, method)
	}
	return nil
}

func fixtureIdentity(epoch uint64, name string) contract.Identity {
	return contract.Identity{ContextID: name, BackendEpoch: epoch, Generation: 1}
}

func TestAdapterProtocolMatrix(t *testing.T) {
	t.Parallel()
	for _, release := range SupportedReleases() {
		t.Run(release.Version, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			a := adapterFixture(t, release, 9)
			keeper := newKeeperFixture(t, a, "41")
			handle, err := a.Initialize(t.Context(), fixtureIdentity(9, "context-a"), keeper, map[string]any{})
			c.Assert(err, qt.IsNil)
			c.Assert(handle, qt.Equals, Handle{BackendEpoch: 9, SessionID: "41"})
			c.Assert(keeper.methods, qt.DeepEquals, []string{"gopls/handshake", "initialize", "initialized"})
			status, err := a.Status(handle)
			c.Assert(err, qt.IsNil)
			c.Assert(status, qt.Equals, Readiness{ProcessStarted: true, LSPInitialized: true})
			endpoint, err := a.Endpoint(t.Context(), handle)
			c.Assert(err, qt.IsNil)
			c.Assert(endpoint, qt.Equals, "http://127.0.0.1:55501/sessions/41")
		})
	}
}

func TestAdapterRejectsMalformedProtocolFields(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		method string
		field  string
		value  any
	}{
		{name: "missing session", method: "handshake", field: "sessionID", value: nil},
		{name: "numeric session", method: "handshake", field: "sessionID", value: 41},
		{name: "zero session", method: "handshake", field: "sessionID", value: "0"},
		{name: "route injection", method: "handshake", field: "sessionID", value: "41/../../sessions/1"},
		{name: "ambiguous numeric ID", method: "handshake", field: "sessionID", value: "041"},
		{name: "missing executable", method: "handshake", field: "goplsPath", value: nil},
		{name: "wrong executable", method: "handshake", field: "goplsPath", value: "/private/secret/backend"},
		{name: "missing debug", method: "handshake", field: "debugAddr", value: nil},
		{name: "wrong debug", method: "handshake", field: "debugAddr", value: "127.0.0.1:55501"},
		{name: "missing capabilities", method: "initialize", field: "capabilities", value: nil},
		{name: "array capabilities", method: "initialize", field: "capabilities", value: []any{}},
		{name: "missing server", method: "initialize", field: "serverInfo", value: nil},
		{name: "wrong server", method: "initialize", field: "serverInfo", value: map[string]string{"name": "other"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			a := adapterFixture(t, SupportedReleases()[0], 3)
			keeper := newKeeperFixture(t, a, "41")
			data := &keeper.handshake
			if test.method == "initialize" {
				data = &keeper.initialize
			}
			var fields map[string]any
			c.Assert(json.Unmarshal(*data, &fields), qt.IsNil)
			if test.value == nil {
				delete(fields, test.field)
			} else {
				fields[test.field] = test.value
			}
			modified, err := json.Marshal(fields)
			c.Assert(err, qt.IsNil)
			*data = modified
			handle, err := a.Initialize(t.Context(), fixtureIdentity(3, "context"), keeper, nil)
			c.Assert(err, qt.IsNotNil)
			c.Assert(handle, qt.Equals, Handle{})
			c.Assert(err.Error(), qt.Not(qt.Contains), "secret")
			c.Assert(a.Check(t.Context(), Handle{BackendEpoch: 3, SessionID: "41"}), qt.IsNotNil)
		})
	}
}

func TestConcurrentKeeperIdentityIsConnectionScoped(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	a := adapterFixture(t, SupportedReleases()[0], 7)
	const count = 8
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{}, count)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	keepers := make([]*keeperFixture, count)
	for i := range keepers {
		keepers[i] = newKeeperFixture(t, a, strconv.Itoa(100+i))
		keepers[i].hook = func(ctx context.Context, method string) error {
			if method == "gopls/handshake" {
				entered <- struct{}{}
				select {
				case <-gate:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
	}
	type result struct {
		index  int
		handle Handle
		err    error
	}
	results := make(chan result, count)
	for i, keeper := range keepers {
		go func() {
			handle, err := a.Initialize(ctx, fixtureIdentity(7, fmt.Sprintf("context-%d", i)), keeper, nil)
			results <- result{i, handle, err}
		}()
	}
	for arrived := 0; arrived < count; {
		select {
		case <-entered:
			arrived++
		case result := <-results:
			t.Fatalf("keeper %d returned before all handshakes arrived: %v", result.index, result.err)
		case <-ctx.Done():
			t.Fatalf("waiting for handshakes: %v (%d/%d arrived)", ctx.Err(), arrived, count)
		}
	}
	release()
	for range count {
		select {
		case result := <-results:
			c.Assert(result.err, qt.IsNil)
			c.Assert(result.handle.SessionID, qt.Equals, strconv.Itoa(100+result.index))
			c.Assert(a.Check(t.Context(), result.handle), qt.IsNil)
		case <-ctx.Done():
			t.Fatalf("waiting for keeper initialization: %v", ctx.Err())
		}
	}
}

func TestAdapterRejectsRetiredAndRecycledHandles(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	old := adapterFixture(t, SupportedReleases()[0], 1)
	handle, err := old.Initialize(t.Context(), fixtureIdentity(1, "context"), newKeeperFixture(t, old, "41"), nil)
	c.Assert(err, qt.IsNil)
	old.RetireSession(handle)
	_, err = old.Initialize(t.Context(), fixtureIdentity(1, "context-new"), newKeeperFixture(t, old, "41"), nil)
	assertExecutableCode(t, err, contract.CodeUnsupportedBackend)
	assertExecutableCode(t, old.Check(t.Context(), handle), contract.CodeStaleGeneration)
	old.Retire()
	next := adapterFixture(t, SupportedReleases()[0], 2)
	current, err := next.Initialize(t.Context(), fixtureIdentity(2, "context"), newKeeperFixture(t, next, "41"), nil)
	c.Assert(err, qt.IsNil)
	assertExecutableCode(t, old.Check(t.Context(), current), contract.CodeStaleGeneration)
	assertExecutableCode(t, next.Check(t.Context(), handle), contract.CodeStaleGeneration)
	c.Assert(next.Check(t.Context(), current), qt.IsNil)
}

func TestAdapterCancellationWinsBufferedSuccess(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"gopls/handshake", "initialize", "initialized"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			a := adapterFixture(t, SupportedReleases()[0], 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			keeper := newKeeperFixture(t, a, "41")
			keeper.hook = func(_ context.Context, called string) error {
				if called == method {
					cancel()
				}
				return nil
			}
			_, err := a.Initialize(ctx, fixtureIdentity(1, "context"), keeper, nil)
			assertExecutableCode(t, err, contract.CodeCancelled)
			c.Assert(err, qt.ErrorIs, context.Canceled)
			assertExecutableCode(t, a.Check(t.Context(), Handle{BackendEpoch: 1, SessionID: "41"}), contract.CodeStaleGeneration)
		})
	}
}

func TestAdapterUsesOneStartupDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		a := adapterFixture(t, SupportedReleases()[0], 1)
		keeper := newKeeperFixture(t, a, "41")
		keeper.hook = func(ctx context.Context, _ string) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Second):
				return nil
			}
		}
		start := time.Now()
		_, err := a.Initialize(t.Context(), fixtureIdentity(1, "context"), keeper, nil)
		assertExecutableCode(t, err, contract.CodeTimeout)
		c.Assert(time.Since(start), qt.Equals, startupTimeout)
		c.Assert(err, qt.ErrorIs, context.DeadlineExceeded)
	})
}

func TestAdapterRejectsDiscoveryChangeDuringInitialize(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	a := adapterFixture(t, SupportedReleases()[0], 1)
	keeper := newKeeperFixture(t, a, "41")
	keeper.hook = func(_ context.Context, method string) error {
		if method == "initialized" {
			_, err := a.StartupLog().Write([]byte("Gopls MCP daemon: listening on 127.0.0.1:55503\n"))
			c.Assert(err, qt.IsNotNil)
		}
		return nil
	}
	handle, err := a.Initialize(t.Context(), fixtureIdentity(1, "context"), keeper, nil)
	assertExecutableCode(t, err, contract.CodeUnsupportedBackend)
	c.Assert(handle, qt.Equals, Handle{})
	assertExecutableCode(t, a.Check(t.Context(), Handle{BackendEpoch: 1, SessionID: "41"}), contract.CodeStaleGeneration)
}

func TestAdapterFailureIsSafeAndContextual(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	a := adapterFixture(t, SupportedReleases()[0], 1)
	keeper := newKeeperFixture(t, a, "41")
	private := errors.New("Authorization: Bearer secret; file:///private/project")
	keeper.callError = private
	identity := fixtureIdentity(1, "context")
	_, err := a.Initialize(t.Context(), identity, keeper, nil)
	var failure *Error
	c.Assert(err, qt.ErrorAs, &failure)
	c.Assert(failure.Operation(), qt.Equals, "handshake")
	c.Assert(failure.Data().Identity, qt.Equals, identity)
	c.Assert(failure.Data().Stage, qt.Equals, contract.StageInitializing)
	c.Assert(err, qt.ErrorIs, private)
	data, marshalErr := json.Marshal(err)
	c.Assert(marshalErr, qt.IsNil)
	for _, secret := range []string{"secret", "private/project", "Authorization"} {
		c.Assert(err.Error(), qt.Not(qt.Contains), secret)
		c.Assert(string(data), qt.Not(qt.Contains), secret)
	}
}
