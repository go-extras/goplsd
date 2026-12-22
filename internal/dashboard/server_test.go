package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
)

func quickTiming() Timing {
	return Timing{Watched: 10 * time.Millisecond, Hidden: 50 * time.Millisecond, Release: time.Minute, Exit: 2 * time.Minute, Request: time.Second}
}

func request(c *qt.C, method, target, body string, header map[string]string) (status int, reply string, headers http.Header) {
	c.Helper()
	r, err := http.NewRequestWithContext(c.Context(), method, target, strings.NewReader(body))
	c.Assert(err, qt.IsNil)
	for key, value := range header {
		if key == "Host" {
			r.Host = value
			continue
		}
		r.Header.Set(key, value)
	}
	response, err := http.DefaultClient.Do(r)
	c.Assert(err, qt.IsNil)
	data, err := io.ReadAll(response.Body)
	c.Assert(err, qt.IsNil)
	c.Assert(response.Body.Close(), qt.IsNil)
	return response.StatusCode, string(data), response.Header
}

func TestDashboardAnswersOnlyTheHolderOfTheLink(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	links := make(chan string, 1)
	var opened atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			Read:   func(context.Context) (json.RawMessage, error) { return encode(c, fixture(time.Now())), nil },
			Timing: quickTiming(),
			Ready:  func(link string) error { links <- link; return nil },
			Opened: func() { opened.Add(1) },
		})
	}()
	link, err := url.Parse(<-links)
	c.Assert(err, qt.IsNil)
	c.Assert(link.Hostname(), qt.Equals, "127.0.0.1")
	base := "http://" + link.Host
	code := strings.TrimPrefix(link.Fragment, "code=")
	c.Assert(len(code) >= 40, qt.IsTrue)
	exchange := `{"code":"` + code + `"}`
	own := map[string]string{"Origin": base, "Content-Type": "application/json"}

	status, body, header := request(c, http.MethodGet, base+"/", "", nil)
	c.Assert(status, qt.Equals, http.StatusOK)
	c.Assert(body, qt.Not(qt.Contains), code)
	c.Assert(header.Get("Content-Security-Policy"), qt.Contains, "default-src 'none'")
	c.Assert(header.Get("Cache-Control"), qt.Equals, "no-store")
	c.Assert(header.Get("Access-Control-Allow-Origin"), qt.Equals, "")

	for name, test := range map[string]struct {
		method, path, body string
		header             map[string]string
		status             int
	}{
		"no token":             {http.MethodGet, "/api/state", "", nil, http.StatusUnauthorized},
		"wrong token":          {http.MethodGet, "/api/state", "", map[string]string{"Authorization": "Bearer " + code}, http.StatusUnauthorized},
		"another host name":    {http.MethodGet, "/", "", map[string]string{"Host": "attacker.test"}, http.StatusForbidden},
		"another origin":       {http.MethodPost, "/api/session", exchange, map[string]string{"Origin": "http://attacker.test", "Content-Type": "application/json"}, http.StatusForbidden},
		"another port":         {http.MethodPost, "/api/session", exchange, map[string]string{"Origin": "http://127.0.0.1:1", "Content-Type": "application/json"}, http.StatusForbidden},
		"no origin":            {http.MethodPost, "/api/session", exchange, map[string]string{"Content-Type": "application/json"}, http.StatusForbidden},
		"form post":            {http.MethodPost, "/api/session", exchange, map[string]string{"Origin": base, "Content-Type": "text/plain"}, http.StatusForbidden},
		"cross-site script":    {http.MethodGet, "/app.js", "", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors"}, http.StatusForbidden},
		"wrong code":           {http.MethodPost, "/api/session", `{"code":"guess"}`, own, http.StatusUnauthorized},
		"empty code":           {http.MethodPost, "/api/session", `{"code":""}`, own, http.StatusUnauthorized},
		"oversized body":       {http.MethodPost, "/api/session", `{"code":"` + strings.Repeat("a", 2048) + `"}`, own, http.StatusBadRequest},
		"write to the state":   {http.MethodPost, "/api/state", "", own, http.StatusMethodNotAllowed},
		"delete":               {http.MethodDelete, "/", "", own, http.StatusMethodNotAllowed},
		"unknown control path": {http.MethodGet, "/api/project.add", "", nil, http.StatusNotFound},
	} {
		status, _, _ := request(c, test.method, base+test.path, test.body, test.header)
		c.Check(status, qt.Equals, test.status, qt.Commentf("%s", name))
	}
	c.Assert(opened.Load(), qt.Equals, int32(0))

	status, body, _ = request(c, http.MethodPost, base+"/api/session", exchange, own)
	c.Assert(status, qt.Equals, http.StatusOK)
	c.Assert(opened.Load(), qt.Equals, int32(1))
	var session struct{ Token string }
	c.Assert(json.Unmarshal([]byte(body), &session), qt.IsNil)
	c.Assert(session.Token, qt.Not(qt.Equals), code)
	status, _, _ = request(c, http.MethodPost, base+"/api/session", exchange, own)
	c.Assert(status, qt.Equals, http.StatusUnauthorized)

	bearer := map[string]string{"Authorization": "Bearer " + session.Token}
	var update Update
	for range 200 {
		status, body, _ = request(c, http.MethodGet, base+"/api/state", "", bearer)
		c.Assert(status, qt.Equals, http.StatusOK)
		c.Assert(json.Unmarshal([]byte(body), &update), qt.IsNil)
		if len(update.Samples) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.Assert(update.Connection, qt.Equals, connectionLive)
	c.Assert(update.View.Projects, qt.HasLen, 3)
	c.Assert(body, qt.Not(qt.Contains), "/private/home")
	status, _, _ = request(c, http.MethodGet, base+"/api/state?after=x", "", bearer)
	c.Assert(status, qt.Equals, http.StatusBadRequest)

	stop()
	c.Assert(<-done, qt.IsNil)
	c.Assert(opened.Load(), qt.Equals, int32(1))
}

func TestMonitorReadsOnlyForAnOpenPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		var reads atomic.Int32
		m := newMonitor(func(context.Context) (json.RawMessage, error) {
			reads.Add(1)
			return encode(c, fixture(time.Now())), nil
		}, false, DefaultTiming())
		ended := make(chan struct{})
		go func() { defer close(ended); m.run(t.Context()) }()
		time.Sleep(time.Minute)
		synctest.Wait()
		c.Assert(reads.Load(), qt.Equals, int32(0))

		// A visible page reads once a second.
		var after uint64
		for range 30 {
			after = m.update(after, true).Seq
			time.Sleep(time.Second)
		}
		synctest.Wait()
		c.Assert(reads.Load() >= 29 && reads.Load() <= 31, qt.IsTrue, qt.Commentf("%d reads", reads.Load()))
		update := m.update(after, true)
		c.Assert(len(update.Samples) <= 2, qt.IsTrue)
		c.Assert(m.update(0, true).Samples, qt.HasLen, int(reads.Load()))

		// A page in the background keeps a coarser history without gaps.
		before := reads.Load()
		for range 2 {
			time.Sleep(time.Minute)
			m.update(update.Seq, false)
		}
		synctest.Wait()
		hidden := reads.Load() - before
		c.Assert(hidden >= 23 && hidden <= 28, qt.IsTrue, qt.Commentf("%d reads", hidden))
		for _, sample := range m.update(0, false).Samples {
			c.Assert(sample.Gap, qt.IsFalse)
		}

		// A closed page stops the reads, frees the history and ends the run.
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		before = reads.Load()
		m.mu.Lock()
		c.Assert(m.history.samples, qt.HasLen, 0)
		c.Assert(m.history.last, qt.IsNil)
		m.mu.Unlock()
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		c.Assert(reads.Load(), qt.Equals, before)
		select {
		case <-ended:
		default:
			t.Fatal("the monitor still runs")
		}
	})
}

func TestMonitorKeepsTheLastViewWhileTheServiceIsAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		var away atomic.Bool
		m := newMonitor(func(context.Context) (json.RawMessage, error) {
			if away.Load() {
				return nil, errors.New("no service")
			}
			return encode(c, fixture(time.Now())), nil
		}, false, DefaultTiming())
		go m.run(t.Context())
		watch := func(seconds int) Update {
			for range seconds {
				m.update(0, true)
				time.Sleep(time.Second)
			}
			synctest.Wait()
			return m.update(0, true)
		}
		live := watch(3)
		c.Assert(live.Connection, qt.Equals, connectionLive)
		away.Store(true)
		lost := watch(5)
		c.Assert(lost.Connection, qt.Equals, connectionLost)
		c.Assert(lost.Now.Sub(lost.Since) >= 4*time.Second, qt.IsTrue)
		c.Assert(lost.View.SampledAt.Before(lost.Since), qt.IsTrue)
		c.Assert(lost.Events, qt.HasLen, 1)
		samples := len(lost.Samples)
		away.Store(false)
		back := watch(3)
		c.Assert(back.Connection, qt.Equals, connectionLive)
		c.Assert(back.Samples[samples].Gap, qt.IsTrue)

		// A page that knows a later history than this process starts over.
		c.Assert(m.update(1<<40, true).Restarted, qt.IsTrue)
	})
}

func TestMonitorReportsAnOlderService(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		m := newMonitor(func(context.Context) (json.RawMessage, error) { return encode(c, fixture(time.Time{})), nil }, false, DefaultTiming())
		go m.run(t.Context())
		m.update(0, true)
		time.Sleep(time.Second)
		synctest.Wait()
		c.Assert(m.update(0, true).Connection, qt.Equals, connectionOld)
	})
}

// A page that returns in the background wakes the monitor even when the
// service never answered and there is no history to release.
func TestMonitorResumesForAHiddenPageAfterFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		var reads atomic.Int32
		m := newMonitor(func(context.Context) (json.RawMessage, error) {
			reads.Add(1)
			return nil, errors.New("no service")
		}, false, DefaultTiming())
		go m.run(t.Context())
		m.update(0, true)
		time.Sleep(DefaultTiming().Release + time.Minute)
		synctest.Wait()
		before := reads.Load()
		c.Assert(before > 0, qt.IsTrue)
		m.update(0, false)
		time.Sleep(time.Second)
		synctest.Wait()
		c.Assert(reads.Load() > before, qt.IsTrue)
	})
}
