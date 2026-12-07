package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/service"
)

func TestRelativeRootResolvedByLauncher(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"mcp", "doctor", "project.add"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			want, err := filepath.Abs(filepath.Join("..", "workspace"))
			c.Assert(err, qt.IsNil)
			opt, err := parse(operation, []string{"--root", filepath.Join("..", "workspace")})
			c.Assert(err, qt.IsNil)
			c.Assert(opt.root, qt.Equals, want)
		})
	}
}

func TestExperimentalArtifactStoreBelongsToServe(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	want, err := filepath.Abs("artifacts")
	c.Assert(err, qt.IsNil)
	opt, err := parse("serve", []string{"--experimental-artifact-store", "artifacts"})
	c.Assert(err, qt.IsNil)
	c.Assert(opt.artifactStore, qt.Equals, want)
	_, err = parse("mcp", []string{"--experimental-artifact-store", "artifacts"})
	c.Assert(err, qt.ErrorMatches, `--experimental-artifact-store requires serve`)
}

func TestNoArtifactStoreRequiresServe(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	opt, err := parse("serve", []string{"--no-artifact-store"})
	c.Assert(err, qt.IsNil)
	c.Check(opt.noArtifactStore, qt.IsTrue)
	_, err = parse("mcp", []string{"--no-artifact-store"})
	c.Check(err, qt.ErrorMatches, `--no-artifact-store requires serve`)
	_, err = parse("serve", []string{"--no-artifact-store", "--experimental-artifact-store", "artifacts"})
	c.Check(err, qt.ErrorMatches, `--no-artifact-store cannot be combined with --experimental-artifact-store`)
}

type observedWriteConn struct {
	net.Conn
	writing chan struct{}
}

func (c *observedWriteConn) Write(data []byte) (int, error) {
	close(c.writing)
	return c.Conn.Write(data)
}

func TestManagementHandshakeCancellation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		read bool
	}{{"blocked request write", false}, {"blocked response read", true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			left, right := net.Pipe()
			t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
			conn := &observedWriteConn{Conn: left, writing: make(chan struct{})}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, _, _, err := handshake(ctx, conn, service.Request{Version: 1, Operation: "status"})
				done <- err
			}()
			<-conn.writing
			if test.read {
				_, err := bufio.NewReader(right).ReadString('\n')
				c.Assert(err, qt.IsNil)
			}
			cancel()
			select {
			case err := <-done:
				typed, ok := errors.AsType[*contract.Error](err)
				c.Assert(ok, qt.IsTrue)
				c.Assert(typed.Data().Code, qt.Equals, contract.CodeCancelled)
				c.Assert(err, qt.ErrorIs, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("management handshake ignored process cancellation")
			}
		})
	}
}

func TestHumanOutputKeepsIntegerPrecisionAndCommittedResult(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	var out strings.Builder
	data := json.RawMessage(`{"committed":true,"revision":18446744073709551615,"backendEpoch":9007199254740993}`)
	failure := contract.NewError(contract.CodeTimeout, contract.Identity{}, nil).Data()
	c.Assert(human(&out, response{Result: data, Error: &failure}), qt.IsNil)
	c.Assert(out.String(), qt.Contains, "timeout:")
	c.Assert(out.String(), qt.Contains, "18446744073709551615")
	c.Assert(out.String(), qt.Contains, "9007199254740993")
	c.Assert(out.String(), qt.Contains, `"committed": true`)
}
