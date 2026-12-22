// Package dashboard serves a read-only live view of the service to one
// browser on this computer. It runs in its own process, reads the same status
// that the command line shows, and holds a bounded history only while a page
// is open.
package dashboard

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed assets
var assets embed.FS

// Options configures one dashboard process.
type Options struct {
	// Read returns the result of the service's status operation.
	Read func(context.Context) (json.RawMessage, error)
	// IncludePaths adds absolute project and checkout paths to the page.
	IncludePaths bool
	Timing       Timing
	// Ready receives the link once the server listens.
	Ready func(link string) error
	// Opened runs after the link has been used, or when it can no longer be.
	Opened func()
}

// Run serves the page on a loopback port until ctx ends or no page has been
// open for a while.
func Run(ctx context.Context, options Options) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	server, err := newServer(newMonitor(options.Read, options.IncludePaths, options.Timing), listener.Addr().String())
	if err != nil {
		return errors.Join(err, listener.Close())
	}
	opened := sync.OnceFunc(func() {
		if options.Opened != nil {
			options.Opened()
		}
	})
	server.opened = opened
	defer opened()
	web := &http.Server{Handler: server, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return ctx }}
	served := make(chan error, 1)
	go func() { served <- web.Serve(listener) }()
	if err := options.Ready(server.link()); err != nil {
		return errors.Join(err, web.Close(), ignoreClosed(<-served))
	}
	monitored := make(chan struct{})
	go func() {
		defer close(monitored)
		server.monitor.run(ctx)
	}()
	select {
	case err = <-served:
		stop()
		<-monitored
		return errors.Join(ignoreClosed(err), web.Close())
	case <-monitored:
	}
	stop()
	return errors.Join(web.Close(), ignoreClosed(<-served))
}

func ignoreClosed(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type server struct {
	monitor *monitor
	address string
	mux     *http.ServeMux
	opened  func()

	mu    sync.Mutex
	code  string
	token string
}

func newServer(m *monitor, address string) (*server, error) {
	code, err := secret()
	if err != nil {
		return nil, err
	}
	token, err := secret()
	if err != nil {
		return nil, err
	}
	files, err := fs.Sub(assets, "assets")
	if err != nil {
		return nil, err
	}
	s := &server{monitor: m, address: address, mux: http.NewServeMux(), opened: func() {}, code: code, token: token}
	s.mux.Handle("GET /", http.FileServerFS(files))
	s.mux.HandleFunc("POST /api/session", s.session)
	s.mux.HandleFunc("GET /api/state", s.state)
	return s, nil
}

func secret() (string, error) {
	var data [32]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data[:]), nil
}

// link carries the code in the fragment, which a browser never sends to a
// server or in a Referer header.
func (s *server) link() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return "http://" + s.address + "/#code=" + s.code
}

const contentPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'; require-trusted-types-for 'script'"

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Content-Security-Policy", contentPolicy)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Cross-Origin-Opener-Policy", "same-origin")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	header.Set("Cache-Control", "no-store")
	// The Host check stops a page that points its own name at 127.0.0.1.
	if r.Host != s.address || !sameOrigin(r, s.address) {
		refuse(w, http.StatusForbidden)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func sameOrigin(r *http.Request, address string) bool {
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+address {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	default:
		// The link can be followed from anywhere, but only as a page.
		return r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Method == http.MethodGet && r.URL.Path == "/"
	}
}

func refuse(w http.ResponseWriter, status int) { http.Error(w, http.StatusText(status), status) }

// session exchanges the one-time code from the link for the token that the
// page keeps for its tab.
func (s *server) session(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Code string `json:"code"`
	}
	if r.Header.Get("Origin") == "" || r.Header.Get("Content-Type") != "application/json" {
		refuse(w, http.StatusForbidden)
		return
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&request); err != nil {
		refuse(w, http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	valid := s.code != "" && subtle.ConstantTimeCompare([]byte(request.Code), []byte(s.code)) == 1
	if valid {
		s.code = ""
	}
	s.mu.Unlock()
	if !valid {
		refuse(w, http.StatusUnauthorized)
		return
	}
	s.opened()
	reply(w, map[string]string{"token": s.token})
}

func (s *server) state(w http.ResponseWriter, r *http.Request) {
	token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found || subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) != 1 {
		refuse(w, http.StatusUnauthorized)
		return
	}
	query := r.URL.Query()
	var after uint64
	if text := query.Get("after"); text != "" {
		var err error
		if after, err = strconv.ParseUint(text, 10, 64); err != nil {
			refuse(w, http.StatusBadRequest)
			return
		}
	}
	reply(w, s.monitor.update(after, query.Get("hidden") == ""))
}

func reply(w http.ResponseWriter, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		refuse(w, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// A failed write means that the page is gone. There is nobody to tell.
	_, _ = w.Write(data) //nolint:errcheck // see above
}
