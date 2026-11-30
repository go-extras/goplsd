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
)

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params params          `json:"params"`
}

func (e *engine) dispatch(ctx context.Context, r request) (any, error) {
	switch r.Method {
	case "index", "attach":
		return e.publish(ctx, r.Params, false)
	case "update":
		return e.publish(ctx, r.Params, true)
	case "definition", "references":
		return e.query(r.Params, r.Method == "references")
	case "release":
		return nil, e.release(r.Params)
	case "stats":
		return e.stats(), nil
	case "measureLayoutWire":
		return e.measureWire()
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

func (e *engine) serve(conn net.Conn) {
	defer conn.Close()
	lines := bufio.NewScanner(conn)
	lines.Buffer(make([]byte, 4096), 32<<20)
	replies := json.NewEncoder(conn)
	for lines.Scan() {
		var call request
		if err := json.Unmarshal(lines.Bytes(), &call); err != nil || len(call.ID) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		result, err := e.dispatch(ctx, call)
		cancel()
		reply := map[string]any{"jsonrpc": "2.0", "id": call.ID}
		if err != nil {
			// Stderr is owned by the caller and excluded from published results.
			fmt.Fprintln(os.Stderr, err)
			code, message := -32001, "index request rejected"
			if errors.Is(err, errStaleGeneration) {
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
	binary, err := os.Open(goPath)
	if err != nil {
		return "", err
	}
	defer binary.Close()
	key := sha256.New()
	if _, err := io.Copy(key, binary); err != nil {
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

func run() error {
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
	index := &engine{goPath: *goPath, buildKey: key, reuse: *reuse == "on", layout: *layout,
		artifacts: make(map[string]*artifact), checkouts: make(map[string]*checkout),
		totals: metrics{StageNanos: make(map[string]int64), MissReasons: make(map[string]int)}}
	listener, err := net.Listen("unix", *socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(*socket, 0o600); err != nil {
		return err
	}
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go index.serve(conn)
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
