package main

import (
	"cmp"
	"encoding/binary"
	"maps"
	"slices"
)

type row struct {
	start, end uint32
}

type coordinate [5]uint32

type denseOccurrence struct {
	symbol     uint32 // Zero denotes an unsupported target.
	start, end uint32
}

type denseFacts struct {
	fileIDs   map[string]uint32
	files     []string
	symbolIDs map[string]uint32
	symbols   []string
	fileRows  []row
	sites     []denseOccurrence
	defs      map[uint32]coordinate
	refRows   []row
	refs      []coordinate
	postings  []byte
	encoded   bool
	refCount  int
	mapped    map[string]struct{}
}

func (d *denseFacts) intern(symbol string) uint32 {
	if symbol == "" {
		return 0
	}
	if id := d.symbolIDs[symbol]; id != 0 {
		return id
	}
	id := uint32(len(d.symbols))
	d.symbolIDs[symbol] = id
	d.symbols = append(d.symbols, symbol)
	return id
}

func (d *denseFacts) encodeSpan(s span) coordinate {
	return coordinate{d.fileIDs[s.File], uint32(s.StartLine), uint32(s.StartColumn), uint32(s.EndLine), uint32(s.EndColumn)}
}

func (d *denseFacts) decodeSpan(c coordinate) span {
	return span{d.files[c[0]], int(c[1]), int(c[2]), int(c[3]), int(c[4])}
}

func pack(a *plainFacts, compressed bool) *denseFacts {
	d := &denseFacts{
		fileIDs:   make(map[string]uint32, len(a.byFile)),
		files:     slices.Sorted(maps.Keys(a.byFile)),
		symbolIDs: make(map[string]uint32),
		symbols:   []string{""},
		defs:      make(map[uint32]coordinate, len(a.defs)),
		encoded:   compressed,
		mapped:    a.mapped,
	}
	for number, file := range d.files {
		d.fileIDs[file] = uint32(number)
		start := uint32(len(d.sites))
		for _, site := range a.byFile[file] {
			d.sites = append(d.sites, denseOccurrence{d.intern(site.symbol), uint32(site.start), uint32(site.end)})
		}
		d.fileRows = append(d.fileRows, row{start, uint32(len(d.sites))})
	}
	for _, key := range slices.Sorted(maps.Keys(a.defs)) {
		d.defs[d.intern(key)] = d.encodeSpan(a.defs[key])
	}
	d.refRows = make([]row, len(d.symbols))
	for _, key := range slices.Sorted(maps.Keys(a.refs)) {
		coords := make([]coordinate, 0, len(a.refs[key]))
		for _, ref := range a.refs[key] {
			coords = append(coords, d.encodeSpan(ref))
		}
		slices.SortFunc(coords, func(a, b coordinate) int {
			for i := range a {
				if c := cmp.Compare(a[i], b[i]); c != 0 {
					return c
				}
			}
			return 0
		})
		d.refCount += len(coords)
		at := d.symbolIDs[key]
		if compressed {
			start := uint32(len(d.postings))
			var previous coordinate
			for _, current := range coords {
				for field := range current {
					d.postings = binary.AppendVarint(d.postings, int64(current[field])-int64(previous[field]))
				}
				previous = current
			}
			d.refRows[at] = row{start, uint32(len(d.postings))}
		} else {
			start := uint32(len(d.refs))
			d.refs = append(d.refs, coords...)
			d.refRows[at] = row{start, uint32(len(d.refs))}
		}
	}
	return d
}

func (d *denseFacts) lookup(file string, offset int) (occurrence, bool) {
	id, ok := d.fileIDs[file]
	if !ok {
		return occurrence{}, false
	}
	run := d.fileRows[id]
	sites := d.sites[run.start:run.end]
	at, _ := slices.BinarySearchFunc(sites, offset, func(site denseOccurrence, point int) int {
		switch {
		case int(site.end) <= point:
			return -1
		case int(site.start) > point:
			return 1
		default:
			return 0
		}
	})
	if at >= len(sites) {
		return occurrence{}, false
	}
	site := sites[at]
	if int(site.start) > offset || offset >= int(site.end) {
		return occurrence{}, false
	}
	return occurrence{d.symbols[site.symbol], int(site.start), int(site.end), site.symbol != 0}, true
}

func (d *denseFacts) definition(symbol string) (span, bool) {
	value, ok := d.defs[d.symbolIDs[symbol]]
	if !ok {
		return span{}, false
	}
	return d.decodeSpan(value), true
}

func (d *denseFacts) references(symbol string) []span {
	run := d.refRows[d.symbolIDs[symbol]]
	if !d.encoded {
		result := make([]span, 0, run.end-run.start)
		for _, value := range d.refs[run.start:run.end] {
			result = append(result, d.decodeSpan(value))
		}
		return result
	}
	var result []span
	var current coordinate
	stream := d.postings[run.start:run.end]
	for len(stream) > 0 {
		for field := range current {
			delta, length := binary.Varint(stream)
			if length <= 0 {
				panic("corrupt in-memory postings")
			}
			current[field] = uint32(int64(current[field]) + delta)
			stream = stream[length:]
		}
		result = append(result, d.decodeSpan(current))
	}
	return result
}

func (d *denseFacts) postingBytes() int {
	return len(d.postings) + 20*len(d.refs)
}

func (d *denseFacts) hasMappedLocation(symbol string) bool {
	_, ok := d.mapped[symbol]
	return ok
}
