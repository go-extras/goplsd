package semanticindex

import (
	"cmp"
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"slices"
)

type row struct {
	start, end uint32
}

type coordinate [5]uint32

type denseOccurrence struct {
	symbol       uint32 // Zero denotes an unsupported target.
	start, end   uint32
	instantiated bool
}

type denseFacts struct {
	fileIDs             map[string]uint32
	files               []string
	symbolIDs           map[string]uint32
	symbols             []string
	fileRows            []row
	sites               []denseOccurrence
	definitionOverrides map[uint32]uint32
	defs                map[uint32]coordinate
	refRows             []row
	refs                []coordinate
	postings            []byte
	encoded             bool
	refCount            int
	methods             methodIndex
}

type layoutPacker struct {
	*denseFacts
	overflow bool
}

func (d *layoutPacker) number(value int) uint32 {
	if value < 0 || int64(value) > math.MaxUint32 {
		d.overflow = true
		return 0
	}
	return uint32(value)
}

func (d *layoutPacker) intern(symbol string) uint32 {
	if symbol == "" {
		return 0
	}
	if id := d.symbolIDs[symbol]; id != 0 {
		return id
	}
	id := d.number(len(d.symbols))
	d.symbolIDs[symbol] = id
	d.symbols = append(d.symbols, symbol)
	return id
}

func (d *layoutPacker) encodeSpan(s Span) coordinate {
	return coordinate{d.fileIDs[s.File], d.number(s.StartLine), d.number(s.StartColumn), d.number(s.EndLine), d.number(s.EndColumn)}
}

func (d *denseFacts) decodeSpan(c coordinate) Span {
	return Span{d.files[c[0]], int(c[1]), int(c[2]), int(c[3]), int(c[4])}
}

func pack(a *plainFacts, compressed bool) (*denseFacts, error) {
	d := layoutPacker{denseFacts: &denseFacts{
		fileIDs:   make(map[string]uint32, len(a.byFile)),
		files:     slices.Sorted(maps.Keys(a.byFile)),
		symbolIDs: make(map[string]uint32),
		symbols:   []string{""},
		defs:      make(map[uint32]coordinate, len(a.defs)),
		encoded:   compressed,
		methods:   a.methods,
	}}
	for number, file := range d.files {
		d.fileIDs[file] = d.number(number)
		start := d.number(len(d.sites))
		for _, site := range a.byFile[file] {
			index := d.number(len(d.sites))
			d.sites = append(d.sites, denseOccurrence{
				symbol: d.intern(site.symbol), start: d.number(site.start), end: d.number(site.end),
				instantiated: site.instantiated,
			})
			if definition := a.definitionOverrides[file][site.start]; definition != "" {
				if d.definitionOverrides == nil {
					d.definitionOverrides = make(map[uint32]uint32)
				}
				d.definitionOverrides[index] = d.intern(definition)
			}
		}
		d.fileRows = append(d.fileRows, row{start, d.number(len(d.sites))})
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
			start := d.number(len(d.postings))
			var previous coordinate
			for _, current := range coords {
				for field := range current {
					d.postings = binary.AppendVarint(d.postings, int64(current[field])-int64(previous[field]))
				}
				previous = current
			}
			d.refRows[at] = row{start, d.number(len(d.postings))}
		} else {
			start := d.number(len(d.refs))
			d.refs = append(d.refs, coords...)
			d.refRows[at] = row{start, d.number(len(d.refs))}
		}
	}
	if d.overflow {
		return nil, errors.New("package facts exceed the packed layout range")
	}
	return d.denseFacts, nil
}

func (d *denseFacts) lookup(file string, offset int) (selectedOccurrence, bool) {
	id, ok := d.fileIDs[file]
	if !ok {
		return selectedOccurrence{}, false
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
		return selectedOccurrence{}, false
	}
	site := sites[at]
	if int(site.start) > offset || offset >= int(site.end) {
		return selectedOccurrence{}, false
	}
	selected := selectedOccurrence{occurrence: occurrence{
		symbol: d.symbols[site.symbol], start: int(site.start), end: int(site.end),
		supported: site.symbol != 0, instantiated: site.instantiated,
	}}
	// #nosec G115 -- at indexes a packed row whose uint32 endpoints were validated by pack.
	siteIndex := run.start + uint32(at)
	selected.definition = d.symbols[d.definitionOverrides[siteIndex]]
	return selected, true
}

func (d *denseFacts) definition(symbol string) (Span, bool) {
	value, ok := d.defs[d.symbolIDs[symbol]]
	if !ok {
		return Span{}, false
	}
	return d.decodeSpan(value), true
}

func (d *denseFacts) references(symbol string) []Span {
	run := d.refRows[d.symbolIDs[symbol]]
	if !d.encoded {
		result := make([]Span, 0, run.end-run.start)
		for _, value := range d.refs[run.start:run.end] {
			result = append(result, d.decodeSpan(value))
		}
		return result
	}
	var result []Span
	var current coordinate
	stream := d.postings[run.start:run.end]
	for len(stream) > 0 {
		for field := range current {
			delta, length := binary.Varint(stream)
			if length <= 0 {
				panic("corrupt in-memory postings")
			}
			// #nosec G115 -- The in-memory delta reverses a subtraction of two validated uint32 coordinates.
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

func (d *denseFacts) method(symbol string) (methodFact, bool) {
	return d.methods.method(symbol)
}

func (d *denseFacts) correspondingMethods(selected methodFact, accepts func(string) bool) ([]string, methodRefusal) {
	return d.methods.corresponding(selected, accepts)
}

func (d *denseFacts) localCorrespondingMethods(selected methodFact, accepts func(string) bool) ([]string, methodRefusal) {
	return d.methods.localCorresponding(selected, accepts)
}

func (d *denseFacts) concreteUseTargets(selected methodFact, targets map[string]struct{}) ([]string, methodRefusal) {
	return d.methods.concreteUseTargets(selected, targets)
}

func (d *denseFacts) interfaceUseRefusal(selected methodFact, targets map[string]struct{}) methodRefusal {
	return d.methods.interfaceUseRefusal(selected, targets)
}
