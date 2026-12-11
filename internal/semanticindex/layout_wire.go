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
	Symbol       string
	Start, End   int
	Instantiated bool
}

type plainWire struct {
	Sites               map[string][]wireOccurrence
	Defs                map[string]Span
	Refs                map[string][]Span
	DefinitionOverrides map[string]map[int]string
	Methods             methodWire
}

type denseWire struct {
	Files, Symbols      []string
	FileRows            [][2]uint32
	Sites               [][4]uint32
	DefinitionOverrides map[uint32]uint32
	Defs                map[uint32]coordinate
	ReferenceRows       [][2]uint32
	References          []coordinate
	Postings            []byte
	Methods             methodWire
}

type wireDescriptor struct {
	ID, Fingerprint string
	Tricky          bool
	Refusal         string
}

type wireReceiver struct {
	Methods         []wireDescriptor
	IsInterface     bool
	SearchCandidate bool
	LocalOnly       bool
	Refusal         string
}

type wireMethod struct {
	Symbol, ID, Fingerprint string
	Tricky                  bool
	Refusal                 string
	Receiver                int
}

type methodWire struct {
	Receivers     []wireReceiver
	Facts         []wireMethod
	Memberships   []wireMethod
	AnonymousUses []wireMethod
	ExternalUses  []wireMethod
	ConcreteUses  []wireMethod
}

func wireMethods(methods methodIndex) methodWire {
	result := methodWire{}
	receiverIDs := make(map[*receiverMethodSet]int)
	encodeDescriptors := func(methods []*methodDescriptor) []wireDescriptor {
		result := make([]wireDescriptor, len(methods))
		for i, method := range methods {
			result[i] = wireDescriptor{
				ID: method.id, Fingerprint: method.fingerprint,
				Tricky: method.tricky, Refusal: method.refusal.String(),
			}
		}
		return result
	}
	encode := func(fact methodFact) wireMethod {
		id, ok := receiverIDs[fact.receiver]
		if !ok {
			id = len(result.Receivers)
			receiverIDs[fact.receiver] = id
			result.Receivers = append(result.Receivers, wireReceiver{
				Methods: encodeDescriptors(fact.receiver.methods), IsInterface: fact.receiver.isInterface,
				SearchCandidate: fact.receiver.searchCandidate, LocalOnly: fact.receiver.localOnly,
				Refusal: fact.receiver.refusal.String(),
			})
		}
		return wireMethod{
			Symbol: fact.symbol, ID: fact.descriptor.id, Fingerprint: fact.descriptor.fingerprint,
			Tricky: fact.descriptor.tricky, Refusal: fact.descriptor.refusal.String(), Receiver: id,
		}
	}
	for _, fact := range methods.facts {
		result.Facts = append(result.Facts, encode(fact))
	}
	for _, membership := range methods.memberships {
		result.Memberships = append(result.Memberships, encode(membership))
	}
	for _, use := range methods.anonymousUses {
		result.AnonymousUses = append(result.AnonymousUses, encode(use))
	}
	for _, use := range methods.externalUses {
		result.ExternalUses = append(result.ExternalUses, encode(use))
	}
	for _, use := range methods.concreteUses {
		result.ConcreteUses = append(result.ConcreteUses, encode(use))
	}
	return result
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
			facts.definitionOverrides, wireMethods(facts.methods)}
		for file, sites := range facts.byFile {
			values := make([]wireOccurrence, len(sites))
			for i, site := range sites {
				values[i] = wireOccurrence{site.symbol, site.start, site.end, site.instantiated}
			}
			record.Sites[file] = values
		}
		return record
	case *denseFacts:
		record := denseWire{
			Files: facts.files, Symbols: facts.symbols, Defs: facts.defs,
			FileRows: wireRows(facts.fileRows), ReferenceRows: wireRows(facts.refRows),
			References: facts.refs, Postings: facts.postings, Sites: make([][4]uint32, len(facts.sites)),
			DefinitionOverrides: facts.definitionOverrides, Methods: wireMethods(facts.methods),
		}
		for i, site := range facts.sites {
			var instantiated uint32
			if site.instantiated {
				instantiated = 1
			}
			record.Sites[i] = [4]uint32{site.symbol, site.start, site.end, instantiated}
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
