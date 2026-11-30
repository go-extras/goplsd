package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/go-extras/goplsd/internal/semanticindex"
)

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params params          `json:"params"`
}

type params struct {
	semanticindex.Query
	Root string   `json:"root"`
	Tags []string `json:"tags"`
}

func dispatch(ctx context.Context, index *semanticindex.Engine, r request) (any, error) {
	switch r.Method {
	case "index", "attach":
		return index.Attach(ctx, r.Params.Checkout, r.Params.Root, r.Params.Tags)
	case "update":
		return index.Update(ctx, r.Params.Checkout, r.Params.Generation, r.Params.Tags)
	case "definition", "references":
		result, err := index.Lookup(ctx, r.Params.Query, r.Method == "references")
		if err != nil {
			return nil, err
		}
		locations := make([][]any, 0, len(result.Locations))
		for _, loc := range result.Locations {
			locations = append(locations, []any{loc.File, loc.StartLine, loc.StartColumn, loc.EndLine, loc.EndColumn})
		}
		return map[string]any{"checkout": result.Checkout, "generation": result.Generation, "tags": result.Tags,
			"coverage": "complete", "locations": locations, "historical": result.Historical}, nil
	case "release":
		return nil, index.Release(ctx, r.Params.Checkout, r.Params.Generation)
	case "stats":
		return index.Stats(), nil
	case "measureLayoutWire":
		return index.MeasureWire()
	case "probeAllocator":
		if os.Getenv("SHARED_INDEX_ALLOCATOR_DIAGNOSTIC") != "1" {
			return nil, errors.New("allocator diagnostic is disabled")
		}
		return probeAllocator(), nil
	default:
		return nil, errors.New("unknown method")
	}
}

func probeAllocator() any {
	read := func() map[string]uint64 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return map[string]uint64{"heapAllocBytes": m.HeapAlloc, "heapInuseBytes": m.HeapInuse,
			"heapIdleBytes": m.HeapIdle, "heapReleasedBytes": m.HeapReleased, "heapObjects": m.HeapObjects}
	}
	before := read()
	start := time.Now()
	debug.FreeOSMemory()
	elapsed := time.Since(start)
	return map[string]any{"before": before, "after": read(), "wallNanos": elapsed.Nanoseconds()}
}

func serve(index *semanticindex.Engine, conn net.Conn) {
	defer func() {
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	lines := bufio.NewScanner(conn)
	lines.Buffer(make([]byte, 4096), 32<<20)
	replies := json.NewEncoder(conn)
	for lines.Scan() {
		var call request
		if err := json.Unmarshal(lines.Bytes(), &call); err != nil || len(call.ID) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		result, err := dispatch(ctx, index, call)
		cancel()
		reply := map[string]any{"jsonrpc": "2.0", "id": call.ID}
		if err != nil {
			// Stderr is owned by the caller and excluded from published results.
			fmt.Fprintln(os.Stderr, err)
			code, message := -32001, "index request rejected"
			if errors.Is(err, semanticindex.ErrStaleGeneration) {
				code, message = -32002, "stale generation"
			}
			reply["error"] = map[string]any{"code": code, "message": message}
		} else {
			reply["result"] = result
		}
		if err := replies.Encode(reply); err != nil {
			return
		}
	}
}

func buildKey(goPath string) (string, error) {
	// #nosec G304 -- The caller explicitly selects the absolute Go executable to hash.
	binary, err := os.Open(goPath)
	if err != nil {
		return "", err
	}
	key := sha256.New()
	_, readErr := io.Copy(key, binary)
	if err := errors.Join(readErr, binary.Close()); err != nil {
		return "", err
	}
	environment, err := exec.Command(goPath, "env", "-json", "GOOS", "GOARCH", "CGO_ENABLED", "GOWORK",
		"GOFLAGS", "GOAMD64", "GOEXPERIMENT", "GOTOOLCHAIN", "GOROOT").Output()
	if err != nil {
		return "", err
	}
	var values map[string]string
	if err := json.Unmarshal(environment, &values); err != nil {
		return "", err
	}
	if values["GOOS"] != "linux" || values["GOARCH"] != "amd64" || values["CGO_ENABLED"] != "0" ||
		values["GOWORK"] != "off" || values["GOFLAGS"] != "-mod=readonly" || values["GOTOOLCHAIN"] != "local" {
		return "", errors.New("process environment differs from supported build profile")
	}
	key.Write(environment)
	key.Write([]byte("shared-index/v1"))
	return hex.EncodeToString(key.Sum(nil)), nil
}

func run() (err error) {
	socket := flag.String("socket", "", "path to an owned Unix socket")
	goPath := flag.String("go", "", "absolute pinned Go executable path")
	reuse := flag.String("reuse", "on", "share package artifacts across checkout incarnations (on or off)")
	layout := flag.String("layout", "plain", "package artifact layout")
	flag.Parse()
	if !filepath.IsAbs(*socket) || !filepath.IsAbs(*goPath) || (*reuse != "on" && *reuse != "off") || (*layout != "plain" && *layout != "dense" && *layout != "postings") {
		return errors.New("invalid shared-index options")
	}
	key, err := buildKey(*goPath)
	if err != nil {
		return err
	}
	index := semanticindex.New(semanticindex.Config{
		GoExecutable: *goPath, BuildKey: key, Layout: *layout, Reuse: *reuse == "on",
	})
	listener, err := net.Listen("unix", *socket)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, listener.Close()) }()
	if err := os.Chmod(*socket, 0o600); err != nil {
		return err
	}
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go serve(index, conn)
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
