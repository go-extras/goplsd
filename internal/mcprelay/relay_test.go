package mcprelay

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
)

const (
	initialize  = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"clientInfo":{"name":"test"}}}`
	initialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	listChanged = `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`
)

func request(id int, method string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q}`, id, method)
}

func result(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, id)
}

// A peer is one end of a pipe with whole lines.
type peer struct {
	t     *testing.T
	in    *bufio.Reader
	out   io.WriteCloser
	lines chan string
}

func newPeer(t *testing.T, in io.Reader, out io.WriteCloser) *peer {
	p := &peer{t: t, in: bufio.NewReader(in), out: out, lines: make(chan string, 64)}
	go func() {
		defer close(p.lines)
		for {
			line, err := p.in.ReadString('\n')
			if err != nil {
				return
			}
			p.lines <- strings.TrimSuffix(line, "\n")
		}
	}()
	return p
}

func (p *peer) say(lines ...string) {
	p.t.Helper()
	for _, line := range lines {
		_, err := io.WriteString(p.out, line+"\n")
		qt.New(p.t).Assert(err, qt.IsNil)
	}
}

func (p *peer) hears(lines ...string) {
	p.t.Helper()
	for _, want := range lines {
		select {
		case got, ok := <-p.lines:
			qt.New(p.t).Assert(ok, qt.IsTrue, qt.Commentf("closed instead of %s", want))
			qt.New(p.t).Assert(got, qt.Equals, want)
		case <-time.After(time.Hour):
			p.t.Fatalf("no message, want %s", want)
		}
	}
}

func (p *peer) hearsNothing() {
	p.t.Helper()
	synctest.Wait()
	select {
	case got, ok := <-p.lines:
		p.t.Fatalf("unexpected message %q, open %v", got, ok)
	default:
	}
}

// failure returns the code and the text of a refused request.
func (p *peer) failure() (id int, code string, retryable bool) {
	p.t.Helper()
	type data struct {
		Code      string `json:"code"`
		Retryable bool   `json:"retryable"`
	}
	var answer struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool            `json:"isError"`
			Meta    map[string]data `json:"_meta"`
		} `json:"result"`
		Error struct {
			Data data `json:"data"`
		} `json:"error"`
	}
	line := <-p.lines
	qt.New(p.t).Assert(json.Unmarshal([]byte(line), &answer), qt.IsNil, qt.Commentf("%q", line))
	failed := answer.Error.Data
	for _, value := range answer.Result.Meta {
		failed = value
	}
	return answer.ID, failed.Code, failed.Retryable
}

type fixture struct {
	client   *peer
	services chan *peer
	down     atomic.Bool
	refuse   atomic.Bool
	ends     context.CancelFunc
	done     chan error
	running  atomic.Int32
}

func start(t *testing.T) *fixture {
	f := &fixture{services: make(chan *peer, 8), done: make(chan error, 1)}
	inRead, inWrite := io.Pipe()
	outRead, outWrite := io.Pipe()
	f.client = newPeer(t, outRead, inWrite)
	ctx, cancel := context.WithCancel(t.Context())
	f.ends = cancel
	go func() {
		err := Run(ctx, inRead, outWrite, func(context.Context) (Link, error) {
			if f.refuse.Load() {
				return Link{}, ErrPermanent
			}
			if f.down.Load() {
				return Link{}, errors.New("no service")
			}
			near, far := net.Pipe()
			f.services <- newPeer(t, far, far)
			return Link{Conn: near, Reader: bufio.NewReaderSize(near, 4<<20), Companion: func(ctx context.Context) {
				f.running.Add(1)
				<-ctx.Done()
				f.running.Add(-1)
			}}, nil
		})
		f.done <- errors.Join(err, outWrite.Close(), inRead.Close())
	}()
	return f
}

// connected returns the first service after the initialization.
func (f *fixture) connected() *peer {
	service := <-f.services
	f.client.say(initialize)
	service.hears(initialize)
	service.say(result(0))
	f.client.hears(result(0))
	f.client.say(initialized)
	service.hears(initialized)
	return service
}

// returned expects the repeated initialization on the next connection.
func (f *fixture) returned() *peer {
	service := <-f.services
	service.hears(`{"jsonrpc":"2.0","id":"goplsd-relay-initialize","method":"initialize","params":{"clientInfo":{"name":"test"}}}`)
	service.say(`{"jsonrpc":"2.0","id":"goplsd-relay-initialize","result":{}}`)
	service.hears(initialized)
	return service
}

func TestRelaySurvivesARestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := start(t)
		first := f.connected()
		f.client.say(request(1, "tools/call"), request(2, "tools/call"), request(3, "tools/list"))
		first.hears(request(1, "tools/call"), request(2, "tools/call"), request(3, "tools/list"))
		first.say(result(2))
		f.client.hears(result(2))

		f.down.Store(true)
		c.Assert(first.out.Close(), qt.IsNil)
		time.Sleep(3 * time.Second)
		f.client.say(request(4, "tools/call"), request(5, "tools/call"))
		f.client.say(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`)
		f.client.hearsNothing()
		c.Assert(f.running.Load(), qt.Equals, int32(0))
		f.down.Store(false)

		second := f.returned()
		// Only what still needs an answer comes again, in the same order.
		second.hears(request(1, "tools/call"), request(3, "tools/list"), request(4, "tools/call"))
		second.hearsNothing()
		f.client.hears(listChanged)
		second.say(result(4), result(1), result(3))
		f.client.hears(result(4), result(1), result(3))
		c.Assert(f.running.Load(), qt.Equals, int32(1))

		f.client.say(request(6, "tools/call"))
		second.hears(request(6, "tools/call"))
		c.Assert(f.client.out.Close(), qt.IsNil)
		c.Assert(<-f.done, qt.IsNil)
		c.Assert(f.running.Load(), qt.Equals, int32(0))
	})
}

func TestRelayAnswersWhileTheServiceIsAway(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := start(t)
		first := f.connected()
		f.down.Store(true)
		c.Assert(first.out.Close(), qt.IsNil)
		synctest.Wait()

		f.client.say(request(1, "ping"))
		f.client.hears(result(1))
		began := time.Now()
		for id := range maxHeld {
			f.client.say(request(10+id, "tools/call"))
		}
		// One more would overload the next connection.
		f.client.say(request(30, "tools/call"))
		id, code, retryable := f.client.failure()
		c.Assert([]any{id, code, retryable}, qt.DeepEquals, []any{30, "not_ready", true})
		c.Assert(time.Since(began), qt.Equals, time.Duration(0))
		for range maxHeld {
			_, code, retryable = f.client.failure()
			c.Assert([]any{code, retryable}, qt.DeepEquals, []any{"not_ready", true})
		}
		c.Assert(time.Since(began), qt.Equals, holdTime)
		f.client.say(request(40, "tools/list"))
		id, code, retryable = f.client.failure()
		c.Assert([]any{id, code, retryable}, qt.DeepEquals, []any{40, "not_ready", true})

		// The service comes back much later, and nothing old is sent to it.
		time.Sleep(time.Hour)
		f.down.Store(false)
		second := f.returned()
		f.client.hears(listChanged)
		second.hearsNothing()
		f.ends()
		c.Assert(<-f.done, qt.IsNil)
	})
}

func TestRelayGivesUpOnAHarmfulCall(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := start(t)
		service := f.connected()
		f.client.say(request(1, "tools/call"))
		service.hears(request(1, "tools/call"))
		c.Assert(service.out.Close(), qt.IsNil)
		service = f.returned()
		f.client.hears(listChanged)
		service.hears(request(1, "tools/call"))
		c.Assert(service.out.Close(), qt.IsNil)
		id, code, retryable := f.client.failure()
		c.Assert([]any{id, code, retryable}, qt.DeepEquals, []any{1, "backend_failure", false})
		service = f.returned()
		f.client.hears(listChanged)
		service.hearsNothing()
		c.Assert(f.client.out.Close(), qt.IsNil)
		c.Assert(<-f.done, qt.IsNil)
	})
}

// A service that stops first gives up its requests.
func TestRelayRepeatsARequestThatTheServiceGaveUp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := start(t)
		service := f.connected()
		f.client.say(request(1, "tools/call"))
		service.hears(request(1, "tools/call"))
		const gaveUp = `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"cancelled","data":{"code":"cancelled"}}}`
		service.say(gaveUp)
		f.client.hearsNothing()
		c.Assert(service.out.Close(), qt.IsNil)
		service = f.returned()
		f.client.hears(listChanged)
		service.hears(request(1, "tools/call"))

		// Without a restart the client gets the answer.
		service.say(gaveUp)
		began := time.Now()
		f.client.hears(gaveUp)
		c.Assert(time.Since(began), qt.Equals, stopGrace)
		f.ends()
		c.Assert(<-f.done, qt.IsNil)
	})
}

// Two services count their requests from one. The client must not confuse them.
func TestRelayDropsAnswersToAnEarlierService(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := start(t)
		service := f.connected()
		shown := func(n int) string {
			return fmt.Sprintf(`{"jsonrpc":"2.0","id":"goplsd-relay-%d","method":"roots/list"}`, n)
		}
		answer := func(n int) string {
			return fmt.Sprintf(`{"jsonrpc":"2.0","id":"goplsd-relay-%d","result":{"n":%d}}`, n, n)
		}
		service.say(`{"jsonrpc":"2.0","id":1,"method":"roots/list"}`, `{"jsonrpc":"2.0","id":2,"method":"roots/list"}`)
		f.client.hears(shown(1), shown(2))
		f.client.say(answer(1))
		service.hears(`{"jsonrpc":"2.0","id":1,"result":{"n":1}}`)
		c.Assert(service.out.Close(), qt.IsNil)
		service = f.returned()
		f.client.hears(listChanged)
		service.say(`{"jsonrpc":"2.0","id":1,"method":"roots/list"}`, `{"jsonrpc":"2.0","id":2,"method":"roots/list"}`)
		f.client.hears(shown(3), shown(4))
		f.client.say(answer(4), answer(2), answer(4))
		service.hears(`{"jsonrpc":"2.0","id":2,"result":{"n":4}}`)
		service.say(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
		f.client.hears(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"goplsd-relay-3"}}`)
		f.client.say(answer(3))
		service.hearsNothing()
		f.ends()
		c.Assert(<-f.done, qt.IsNil)
	})
}

func TestRelayEndsWithTheClient(t *testing.T) {
	t.Parallel()
	t.Run("during the restart", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			c := qt.New(t)
			f := start(t)
			service := f.connected()
			f.down.Store(true)
			c.Assert(service.out.Close(), qt.IsNil)
			synctest.Wait()
			c.Assert(f.client.out.Close(), qt.IsNil)
			c.Assert(<-f.done, qt.IsNil)
		})
	})
	t.Run("right after a request", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			c := qt.New(t)
			f := start(t)
			f.client.say(initialize)
			c.Assert(f.client.out.Close(), qt.IsNil)
			(<-f.services).hears(initialize)
			c.Assert(<-f.done, qt.IsNil)
		})
	})
}

func TestRelayEndsWhenANewServiceRefusesTheLauncher(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := start(t)
		service := f.connected()
		f.refuse.Store(true)
		c.Assert(service.out.Close(), qt.IsNil)
		c.Assert(<-f.done, qt.ErrorIs, ErrPermanent)
	})
}

func TestRelayEndsWhenANewServiceRefusesTheInitialization(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := start(t)
		c.Assert(f.connected().out.Close(), qt.IsNil)
		refuse := func(failure string) {
			service := <-f.services
			<-service.lines
			service.say(`{"jsonrpc":"2.0","id":"goplsd-relay-initialize","error":` + failure + `}`)
		}
		// A service that is not ready yet does not refuse the client.
		refuse(`{"code":-32603,"message":"overloaded","data":{"code":"overloaded","retryable":true}}`)
		refuse(`{"code":-32603,"message":"cancelled","data":{"code":"cancelled"}}`)
		refuse(`{"code":-32602,"message":"unsupported protocol version"}`)
		err := <-f.done
		c.Assert(err, qt.ErrorIs, ErrPermanent)
		c.Assert(err, qt.ErrorMatches, ".*: initialize: unsupported protocol version")
	})
}

func TestRelayReportsAnAnswerThatDidNotReachTheClient(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		near, far := net.Pipe()
		in, client := io.Pipe()
		out, closed := io.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- Run(t.Context(), in, closed, func(context.Context) (Link, error) {
				return Link{Conn: halfClosed{near}, Reader: bufio.NewReader(near)}, nil
			})
		}()
		service := newPeer(t, far, far)
		_, err := io.WriteString(client, initialize+"\n")
		c.Assert(err, qt.IsNil)
		service.hears(initialize)
		c.Assert(client.Close(), qt.IsNil)
		synctest.Wait()
		c.Assert(out.Close(), qt.IsNil)
		service.say(result(0))
		c.Assert(<-done, qt.ErrorIs, io.ErrClosedPipe)
		c.Assert(far.Close(), qt.IsNil)
	})
}

// halfClosed keeps reading after the end of the requests, as a socket does.
type halfClosed struct{ net.Conn }

func (halfClosed) CloseWrite() error { return nil }

func TestRelayEndsAtAnOversizedMessage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := start(t)
		f.connected()
		go func() {
			_, err := io.WriteString(f.client.out, strings.Repeat("x", bridge.MaxFrame+2))
			c.Check(err, qt.ErrorIs, io.ErrClosedPipe)
		}()
		c.Assert(<-f.done, qt.ErrorMatches, ".*size limit")
	})
}

func TestRelayReportsTheFirstFailure(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	want := errors.New("no service")
	err := Run(t.Context(), strings.NewReader(""), io.Discard, func(context.Context) (Link, error) { return Link{}, want })
	c.Assert(err, qt.ErrorIs, want)
}
