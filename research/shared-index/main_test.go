package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/semanticindex"
)

func TestAllocatorProbeRequiresExplicitOptIn(t *testing.T) {
	t.Setenv("SHARED_INDEX_ALLOCATOR_DIAGNOSTIC", "")
	if _, err := dispatch(t.Context(), nil, request{Method: "probeAllocator"}); err == nil {
		t.Fatal("forced collection was accepted without diagnostic opt-in")
	}
}

func TestResearchWireKeepsLocationAndGenerationFields(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	source := "package fixture\nfunc Lookup() {}\nfunc Use() { Lookup() }\n"
	for file, text := range map[string]string{
		"go.mod":     "module example.test/addon\n\ngo 1.26.11\n",
		"fixture.go": source,
	} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	index := semanticindex.New(semanticindex.Config{
		GoExecutable: goExe, BuildKey: "fixture",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GO111MODULE=on", "GOWORK=off", "GOFLAGS=-mod=readonly",
			"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off"),
		Reuse: true, Layout: "postings",
	})
	publication, err := index.Attach(t.Context(), "fixture", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		serve(index, server)
	}()
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
		<-finished
	})
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	payload := request{ID: json.RawMessage(`"definition"`), Method: "definition",
		Params: params{Query: semanticindex.Query{Checkout: "fixture", Generation: publication.Generation,
			File: "fixture.go", Offset: strings.LastIndex(source, "Lookup")}}}
	if err := json.NewEncoder(client).Encode(payload); err != nil {
		t.Fatal(err)
	}
	reply, err := bufio.NewReader(client).ReadBytes('\n')
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	var got struct {
		ID     string
		Result struct {
			Checkout   string
			Generation uint64
			Coverage   string
			Locations  [][]any
		}
	}
	if err := json.Unmarshal(reply, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "definition" || got.Result.Checkout != "fixture" || got.Result.Generation != publication.Generation ||
		got.Result.Coverage != "complete" || len(got.Result.Locations) != 1 {
		t.Fatalf("unexpected reply: %s", reply)
	}
	loc := got.Result.Locations[0]
	if len(loc) != 5 || loc[0] != "fixture.go" || loc[1] != float64(1) || loc[2] != float64(5) ||
		loc[3] != float64(1) || loc[4] != float64(11) {
		t.Fatalf("unexpected source span: %v", loc)
	}
}
