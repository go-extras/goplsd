//go:build goplsd_backend_qualification

// Copyright 2026 The goplsd Authors. All rights reserved.
// Use of this source code is governed by the repository MIT license.

// This file is copied into the pinned source tree only for qualification tests.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/protocol"
)

type goplsdSessions struct{}

func (goplsdSessions) Session(string) (*cache.Session, protocol.Server) { return nil, nil }
func (goplsdSessions) FirstSession() (*cache.Session, protocol.Server)  { return nil, nil }
func (goplsdSessions) SetSessionExitFunc(func(string))                  {}

type goplsdDiscovery struct{ address chan string }

func (w goplsdDiscovery) Write(data []byte) (int, error) {
	if _, value, ok := strings.Cut(string(data), "GOPLSD_PRIVATE_MCP_V1 "); ok {
		var record struct {
			Address        string `json:"address"`
			Authentication string `json:"authentication"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(value)), &record) == nil && record.Authentication == "bearer-file-v1" {
			select {
			case w.address <- record.Address:
			default:
			}
		}
	}
	return len(data), nil
}

func TestGoplsdPrivateTransportAuthentication(t *testing.T) {
	// Uses only an empty synthetic session registry. The HTTP listener itself is
	// the patched Serve entry point, not a test copy of its authentication logic.
	address, token := goplsdPrivateServer(t, goplsdSessions{})
	ctx := t.Context()
	client := &http.Client{Timeout: time.Second}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut} {
		for _, authorization := range []string{"", "Bearer wrong", "Bearer " + token} {
			request, err := http.NewRequestWithContext(ctx, method, "http://"+address+"/sessions/42?token="+token, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", authorization)
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			data, readErr := io.ReadAll(io.LimitReader(response.Body, 1024))
			closeErr := response.Body.Close()
			if readErr != nil || closeErr != nil {
				t.Fatal(readErr, closeErr)
			}
			want := http.StatusUnauthorized
			if authorization == "Bearer "+token {
				want = http.StatusNotFound
			}
			if response.StatusCode != want {
				t.Fatalf("%s authorization valid=%v: status %d want %d", method, authorization == "Bearer "+token, response.StatusCode, want)
			}
			if strings.Contains(string(data), token) {
				t.Fatal("credential leaked into response")
			}
		}
	}

}

func TestGoplsdPrivateCredentialRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credential")
	for _, value := range []string{"", strings.Repeat("x", 64), strings.Repeat("a", 63), strings.Repeat("a", 65)} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := privateToken(path); err == nil {
			t.Fatal("malformed credential accepted")
		}
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("a", 64)), 0600); err != nil {
		t.Fatal(err)
	}
	if value, err := privateToken(path); err != nil || len(value) != 64 {
		t.Fatal("valid credential refused", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := privateToken(path); err == nil {
			t.Fatal("world-readable credential accepted")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		link := path + ".link"
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		if _, err := privateToken(link); err == nil {
			t.Fatal("credential symlink accepted")
		}
	}
}

func goplsdPrivateServer(t *testing.T, sessions Sessions) (string, string) {
	t.Helper()
	token := strings.Repeat("ab", 32)
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOPLSD_MCP_TOKEN_FILE", path)
	ctx, cancel := context.WithCancel(t.Context())
	addresses := make(chan string, 1)
	previous := log.Writer()
	log.SetOutput(goplsdDiscovery{addresses})
	done := make(chan struct{})
	var serveErr error
	go func() { serveErr = Serve(ctx, "127.0.0.1:0", sessions, true, nil); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
			if !errors.Is(serveErr, http.ErrServerClosed) {
				t.Error("MCP listener shutdown", serveErr)
			}
		case <-time.After(3 * time.Second):
			t.Error("MCP listener did not join")
		}
		log.SetOutput(previous)
	})
	select {
	case address := <-addresses:
		return address, token
	case <-done:
		t.Fatal("startup", serveErr)
	case <-time.After(10 * time.Second):
		t.Fatal("MCP listener startup expired")
	}
	return "", ""
}
