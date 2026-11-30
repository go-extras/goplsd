package semanticindex

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"runtime"
	"slices"
	"time"
)

type wireOccurrence struct {
	Symbol     string
	Start, End int
}

type plainWire struct {
	Sites  map[string][]wireOccurrence
	Defs   map[string]Span
	Refs   map[string][]Span
	Mapped []string
}

type denseWire struct {
	Files, Symbols []string
	FileRows       [][2]uint32
	Sites          [][3]uint32
	Defs           map[uint32]coordinate
	ReferenceRows  [][2]uint32
	References     []coordinate
	Postings       []byte
	Mapped         []string
}

func wireRows(rows []row) [][2]uint32 {
	result := make([][2]uint32, len(rows))
	for i, row := range rows {
		result[i] = [2]uint32{row.start, row.end}
	}
	return result
}

func wireFacts(facts factIndex) any {
	switch facts := facts.(type) {
	case *plainFacts:
		record := plainWire{make(map[string][]wireOccurrence, len(facts.byFile)), facts.defs, facts.refs,
			slices.Sorted(maps.Keys(facts.mapped))}
		for file, sites := range facts.byFile {
			values := make([]wireOccurrence, len(sites))
			for i, site := range sites {
				values[i] = wireOccurrence{site.symbol, site.start, site.end}
			}
			record.Sites[file] = values
		}
		return record
	case *denseFacts:
		record := denseWire{
			Files: facts.files, Symbols: facts.symbols, Defs: facts.defs,
			FileRows: wireRows(facts.fileRows), ReferenceRows: wireRows(facts.refRows),
			References: facts.refs, Postings: facts.postings, Sites: make([][3]uint32, len(facts.sites)),
			Mapped: slices.Sorted(maps.Keys(facts.mapped)),
		}
		for i, site := range facts.sites {
			record.Sites[i] = [3]uint32{site.symbol, site.start, site.end}
		}
		return record
	default:
		return nil
	}
}

// MeasureWire measures temporary encoding of the live package artifacts.
func (e *Engine) MeasureWire() (result any, err error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	file, err := os.CreateTemp(".", "layout-*.jsonl")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close(), os.Remove(file.Name())) }()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	encoder := json.NewEncoder(file)
	for _, key := range slices.Sorted(maps.Keys(e.artifacts)) {
		a := e.artifacts[key]
		err := encoder.Encode(struct {
			Key     string
			Exports []byte
			Facts   any
		}{key, a.exports, wireFacts(a.facts)})
		if err != nil {
			return nil, err
		}
	}
	if err := file.Sync(); err != nil {
		return nil, err
	}
	stat, err := file.Stat()
	if err != nil {
		return nil, err
	}
	elapsed := time.Since(start).Nanoseconds()
	runtime.ReadMemStats(&after)
	return map[string]any{"fileBytes": stat.Size(), "encodedPackages": len(e.artifacts), "wallNanos": elapsed,
		"allocBytes": after.TotalAlloc - before.TotalAlloc, "heapBeforeBytes": before.HeapAlloc,
		"heapAfterBytes": after.HeapAlloc, "format": "jsonl-v1"}, nil
}
