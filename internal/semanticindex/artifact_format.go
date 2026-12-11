package semanticindex

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/go-extras/goplsd/internal/watch"
)

// A persisted package artifact is the magic, the format version as a
// little-endian uint16, the body, and the SHA-256 digest of everything before
// it. docs/semantic-artifact-format.md describes the body. Any change to the
// body or to the meaning of a field needs a new version; the golden vector
// test fails until it gets one.
const (
	artifactMagic         = "GPLSDART"
	artifactFormatVersion = 6
	artifactHeaderSize    = len(artifactMagic) + 2
)

var (
	// errArtifactVersion marks a payload of another format version. It is
	// refused, never interpreted.
	errArtifactVersion = errors.New("unsupported semantic artifact format version")
	// errArtifactCorrupt marks a payload that cannot be trusted.
	errArtifactCorrupt = errors.New("corrupt semantic artifact payload")
	// errArtifactLayout marks an artifact the format does not represent.
	errArtifactLayout = errors.New("semantic artifact cannot be persisted")
)

const (
	artifactSourceExports = 1 << iota
	artifactDependency
	artifactFacts
	artifactFlags = artifactSourceExports | artifactDependency | artifactFacts
)

const (
	receiverInterface = 1 << iota
	receiverSearchCandidate
	receiverLocalOnly
	receiverFlags = receiverInterface | receiverSearchCandidate | receiverLocalOnly
)

// Minimum encoded sizes bound every count by the bytes that remain, so a
// corrupt count cannot cause a large allocation.
const (
	rowBytes        = 2
	siteBytes       = 4
	overrideBytes   = 2
	definitionBytes = 1 + len(coordinate{})
	headerBytes     = 2 + sha256.Size
	fileBytes       = 2 + sha256.Size
	descriptorBytes = 4
	receiverBytes   = 3
	methodFactBytes = 3
)

// encodeArtifact returns the canonical payload of a. Only the production
// postings layout is represented. Equal artifacts have equal payloads.
func encodeArtifact(a *artifact) ([]byte, error) {
	w := artifactWriter{buf: make([]byte, 0, artifactHeaderSize+len(a.exports)+1024)}
	w.buf = append(w.buf, artifactMagic...)
	w.buf = binary.LittleEndian.AppendUint16(w.buf, artifactFormatVersion)
	w.putString(a.key)
	w.putString(a.local)
	w.putString(a.importerKey)
	var flags uint64
	if a.sourceExports {
		flags |= artifactSourceExports
	}
	if a.dependency != nil {
		flags |= artifactDependency
	}
	var dense *denseFacts
	if a.facts != nil {
		facts, ok := a.facts.(*denseFacts)
		if !ok || facts == nil || !facts.encoded {
			return nil, fmt.Errorf("%w: facts are not in the postings layout", errArtifactLayout)
		}
		dense = facts
		flags |= artifactFacts
	}
	w.putUint(flags)
	w.putString(a.compilerExport)
	w.putBytes(a.exports)
	w.putLength(len(a.headers))
	for _, name := range slices.Sorted(maps.Keys(a.headers)) {
		header := a.headers[name]
		w.putString(name)
		w.putInt(int64(header.Bytes))
		w.buf = append(w.buf, header.Digest[:]...)
	}
	if a.dependency != nil {
		w.putDependency(a.dependency)
	}
	if dense != nil {
		w.putFacts(dense)
	}
	if w.err != nil {
		return nil, w.err
	}
	sum := sha256.Sum256(w.buf)
	return append(w.buf, sum[:]...), nil
}

// decodeArtifact restores the artifact stored under key. It does not retain
// data. Any error means the caller must recompute the package.
func decodeArtifact(data []byte, key string) (*artifact, error) {
	result, err := parseArtifact(data)
	if err != nil {
		return nil, err
	}
	if result.key != key {
		return nil, fmt.Errorf("%w: stored under another key", errArtifactCorrupt)
	}
	return result, nil
}

func parseArtifact(data []byte) (*artifact, error) {
	if len(data) < artifactHeaderSize || string(data[:len(artifactMagic)]) != artifactMagic {
		return nil, errArtifactCorrupt
	}
	if version := binary.LittleEndian.Uint16(data[len(artifactMagic):]); version != artifactFormatVersion {
		return nil, fmt.Errorf("%w %d", errArtifactVersion, version)
	}
	if len(data) < artifactHeaderSize+sha256.Size {
		return nil, errArtifactCorrupt
	}
	body := data[:len(data)-sha256.Size]
	if sum := sha256.Sum256(body); !bytes.Equal(sum[:], data[len(body):]) {
		return nil, errArtifactCorrupt
	}
	r := artifactReader{data: body[artifactHeaderSize:]}
	result := &artifact{key: r.readString(), local: r.readString(), importerKey: r.readString()}
	flags := r.readUint()
	if flags&^artifactFlags != 0 {
		r.fail()
	}
	result.sourceExports = flags&artifactSourceExports != 0
	result.compilerExport = r.readString()
	result.exports = r.readBytes()
	result.headers = r.readHeaders()
	if flags&artifactDependency != 0 {
		result.dependency = r.readDependency()
	}
	if flags&artifactFacts != 0 {
		if facts := r.readFacts(); facts != nil {
			result.facts = facts
		}
	}
	if r.err == nil && len(r.data) != 0 {
		r.fail()
	}
	if r.err != nil {
		return nil, r.err
	}
	return result, nil
}

type artifactWriter struct {
	buf []byte
	err error
}

func (w *artifactWriter) putUint(value uint64) {
	w.buf = binary.AppendUvarint(w.buf, value)
}

func (w *artifactWriter) putInt(value int64) {
	if value < 0 {
		w.err = cmp.Or(w.err, fmt.Errorf("%w: negative size", errArtifactLayout))
		return
	}
	w.putUint(uint64(value))
}

func (w *artifactWriter) putLength(length int) {
	w.putInt(int64(length))
}

func (w *artifactWriter) putBool(value bool) {
	if value {
		w.buf = append(w.buf, 1)
	} else {
		w.buf = append(w.buf, 0)
	}
}

func (w *artifactWriter) putString(value string) {
	w.putLength(len(value))
	w.buf = append(w.buf, value...)
}

func (w *artifactWriter) putBytes(value []byte) {
	w.putLength(len(value))
	w.buf = append(w.buf, value...)
}

func (w *artifactWriter) putModule(value *module, nested bool) {
	w.putBool(value != nil)
	if value == nil {
		return
	}
	for _, field := range []string{value.Path, value.Version, value.Dir, value.GoMod, value.GoVersion} {
		w.putString(field)
	}
	w.putBool(value.Main)
	if nested && value.Replace != nil {
		w.err = cmp.Or(w.err, fmt.Errorf("%w: nested module replacement", errArtifactLayout))
		return
	}
	if !nested {
		w.putModule(value.Replace, true)
	}
}

func (w *artifactWriter) putDependency(value *dependencySource) {
	w.putString(value.dir)
	w.putModule(value.module, false)
	w.putLength(len(value.importMap))
	for _, alias := range slices.Sorted(maps.Keys(value.importMap)) {
		w.putString(alias)
		w.putString(value.importMap[alias])
	}
	w.putLength(len(value.files))
	for _, file := range value.files {
		w.putString(file.name)
		w.buf = append(w.buf, file.digest[:]...)
		w.putInt(file.size)
	}
}

func (w *artifactWriter) putStrings(values []string) {
	w.putLength(len(values))
	for _, value := range values {
		w.putString(value)
	}
}

func (w *artifactWriter) putRows(rows []row) {
	w.putLength(len(rows))
	for _, value := range rows {
		w.putUint(uint64(value.start))
		w.putUint(uint64(value.end))
	}
}

func (w *artifactWriter) putFacts(d *denseFacts) {
	w.putStrings(d.files)
	w.putStrings(d.symbols)
	w.putLength(len(d.sites))
	for _, site := range d.sites {
		w.putUint(uint64(site.symbol))
		w.putUint(uint64(site.start))
		w.putUint(uint64(site.end))
		w.putBool(site.instantiated)
	}
	w.putRows(d.fileRows)
	w.putLength(len(d.definitionOverrides))
	for _, site := range slices.Sorted(maps.Keys(d.definitionOverrides)) {
		w.putUint(uint64(site))
		w.putUint(uint64(d.definitionOverrides[site]))
	}
	w.putLength(len(d.defs))
	for _, symbol := range slices.Sorted(maps.Keys(d.defs)) {
		w.putUint(uint64(symbol))
		for _, field := range d.defs[symbol] {
			w.putUint(uint64(field))
		}
	}
	w.putBytes(d.postings)
	w.putRows(d.refRows)
	w.putLength(d.refCount)
	w.putMethods(d.methods)
}

// putMethods writes the descriptors and receivers once each, in the order
// of their first use, so that restored facts share them as built ones do.
func (w *artifactWriter) putMethods(methods methodIndex) {
	descriptors := make(map[*methodDescriptor]int)
	var descriptorOrder []*methodDescriptor
	describe := func(value *methodDescriptor) int {
		id, ok := descriptors[value]
		if !ok {
			id = len(descriptorOrder)
			descriptors[value] = id
			descriptorOrder = append(descriptorOrder, value)
		}
		return id
	}
	receivers := make(map[*receiverMethodSet]int)
	var receiverOrder []*receiverMethodSet
	all := slices.Concat(methods.lists()...)
	for _, fact := range all {
		if fact.descriptor == nil || fact.receiver == nil {
			w.err = cmp.Or(w.err, fmt.Errorf("%w: incomplete method fact", errArtifactLayout))
			return
		}
		if _, ok := receivers[fact.receiver]; !ok {
			receivers[fact.receiver] = len(receiverOrder)
			receiverOrder = append(receiverOrder, fact.receiver)
			for _, method := range fact.receiver.methods {
				describe(method)
			}
		}
		describe(fact.descriptor)
	}
	w.putLength(len(descriptorOrder))
	for _, descriptor := range descriptorOrder {
		w.putString(descriptor.id)
		w.putString(descriptor.fingerprint)
		w.putBool(descriptor.tricky)
		w.putUint(uint64(descriptor.refusal))
	}
	w.putLength(len(receiverOrder))
	for _, receiver := range receiverOrder {
		w.putLength(len(receiver.methods))
		for _, method := range receiver.methods {
			w.putLength(descriptors[method])
		}
		var flags uint64
		if receiver.isInterface {
			flags |= receiverInterface
		}
		if receiver.searchCandidate {
			flags |= receiverSearchCandidate
		}
		if receiver.localOnly {
			flags |= receiverLocalOnly
		}
		w.putUint(flags)
		w.putUint(uint64(receiver.refusal))
	}
	for _, facts := range methods.lists() {
		w.putLength(len(facts))
		for _, fact := range facts {
			w.putString(fact.symbol)
			w.putLength(descriptors[fact.descriptor])
			w.putLength(receivers[fact.receiver])
		}
	}
}

// artifactReader keeps the first failure and returns zero values after it.
type artifactReader struct {
	data []byte
	err  error
}

func (r *artifactReader) fail() {
	if r.err == nil {
		r.err = errArtifactCorrupt
	}
}

func (r *artifactReader) readUint() uint64 {
	if r.err != nil {
		return 0
	}
	value, n := binary.Uvarint(r.data)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.data = r.data[n:]
	return value
}

// readUint32 reads a value of the packed layout.
func (r *artifactReader) readUint32() uint32 {
	value := r.readUint()
	if value > math.MaxUint32 {
		r.fail()
		return 0
	}
	return uint32(value)
}

// readIndex reads an index below limit.
func (r *artifactReader) readIndex(limit int) int {
	value := r.readUint()
	if value >= uint64(max(limit, 0)) {
		r.fail()
		return 0
	}
	return int(value) // #nosec G115 -- value is below limit, an int.
}

func (r *artifactReader) readInt() int {
	value := r.readUint()
	if value > math.MaxInt {
		r.fail()
		return 0
	}
	return int(value) // #nosec G115 -- value was checked against MaxInt.
}

// readCount reads a number of items that each take at least size bytes.
func (r *artifactReader) readCount(size int) int {
	value := r.readUint()
	if value > uint64(len(r.data)/size) { // #nosec G115 -- a length is not negative.
		r.fail()
		return 0
	}
	return int(value) // #nosec G115 -- value is at most the remaining length.
}

func (r *artifactReader) readBool() bool {
	switch r.readUint() {
	case 0:
		return false
	case 1:
		return true
	default:
		r.fail()
		return false
	}
}

func (r *artifactReader) take(length int) []byte {
	if r.err != nil {
		return nil
	}
	if length > len(r.data) {
		r.fail()
		return nil
	}
	value := r.data[:length:length]
	r.data = r.data[length:]
	return value
}

func (r *artifactReader) readString() string {
	return string(r.take(r.readCount(1)))
}

// readBytes copies, so the artifact does not retain the payload.
func (r *artifactReader) readBytes() []byte {
	value := r.take(r.readCount(1))
	if len(value) == 0 {
		return nil
	}
	return bytes.Clone(value)
}

func (r *artifactReader) readDigest() (digest [sha256.Size]byte) {
	copy(digest[:], r.take(sha256.Size))
	return digest
}

// ascending refuses keys out of canonical order or repeated.
func (r *artifactReader) ascending(first bool, previous, current string) {
	if !first && previous >= current {
		r.fail()
	}
}

func (r *artifactReader) readHeaders() map[string]watch.GoHeader {
	count := r.readCount(headerBytes)
	if count == 0 {
		return nil
	}
	result := make(map[string]watch.GoHeader, count)
	previous := ""
	for i := range count {
		name := r.readString()
		r.ascending(i == 0, previous, name)
		previous = name
		result[name] = watch.GoHeader{Bytes: r.readInt(), Digest: r.readDigest()}
	}
	return result
}

func (r *artifactReader) readModule(nested bool) *module {
	if !r.readBool() {
		return nil
	}
	result := &module{Path: r.readString(), Version: r.readString(), Dir: r.readString(),
		GoMod: r.readString(), GoVersion: r.readString(), Main: r.readBool()}
	if !nested {
		result.Replace = r.readModule(true)
	}
	return result
}

func (r *artifactReader) readDependency() *dependencySource {
	result := &dependencySource{dir: r.readString(), module: r.readModule(false)}
	if count := r.readCount(rowBytes); count > 0 {
		result.importMap = make(map[string]string, count)
		previous := ""
		for i := range count {
			alias := r.readString()
			r.ascending(i == 0, previous, alias)
			previous = alias
			result.importMap[alias] = r.readString()
		}
	}
	if count := r.readCount(fileBytes); count > 0 {
		result.files = make([]dependencyFile, count)
		for i := range result.files {
			result.files[i] = dependencyFile{name: r.readString(), digest: r.readDigest(), size: int64(r.readInt())}
		}
	}
	return result
}

func (r *artifactReader) readStrings() []string {
	count := r.readCount(1)
	if count == 0 {
		return nil
	}
	result := make([]string, count)
	for i := range result {
		result[i] = r.readString()
	}
	return result
}

// readRows reads exactly want rows within [0, limit].
func (r *artifactReader) readRows(want, limit int) []row {
	count := r.readCount(rowBytes)
	if count != want {
		r.fail()
		return nil
	}
	if count == 0 {
		return nil
	}
	result := make([]row, count)
	for i := range result {
		result[i] = row{r.readUint32(), r.readUint32()}
		if result[i].start > result[i].end || int64(result[i].end) > int64(limit) {
			r.fail()
		}
	}
	return result
}

func (r *artifactReader) readFacts() *denseFacts {
	d := &denseFacts{encoded: true, files: r.readStrings(), symbols: r.readStrings()}
	if r.err != nil || len(d.symbols) == 0 || d.symbols[0] != "" || len(d.files) > math.MaxUint32 ||
		len(d.symbols) > math.MaxUint32 {
		r.fail()
		return nil
	}
	d.fileIDs = make(map[string]uint32, len(d.files))
	for i, file := range d.files {
		d.fileIDs[file] = uint32(i) // #nosec G115 -- len(d.files) was checked against MaxUint32.
	}
	d.symbolIDs = make(map[string]uint32, len(d.symbols)-1)
	for i, symbol := range d.symbols[1:] {
		d.symbolIDs[symbol] = uint32(i + 1) // #nosec G115 -- len(d.symbols) was checked against MaxUint32.
	}
	// A repeated name would make two IDs answer for one, and only index 0 is
	// the unsupported target.
	if len(d.fileIDs) != len(d.files) || len(d.symbolIDs) != len(d.symbols)-1 || d.symbolIDs[""] != 0 {
		r.fail()
		return nil
	}
	if count := r.readCount(siteBytes); count > 0 {
		d.sites = make([]denseOccurrence, count)
		for i := range d.sites {
			d.sites[i] = denseOccurrence{symbol: uint32(r.readIndex(len(d.symbols))), // #nosec G115 -- below len(d.symbols).
				start: r.readUint32(), end: r.readUint32(), instantiated: r.readBool()}
		}
	}
	d.fileRows = r.readRows(len(d.files), len(d.sites))
	if count := r.readCount(overrideBytes); count > 0 {
		d.definitionOverrides = make(map[uint32]uint32, count)
		previous := -1
		for range count {
			site := r.readIndex(len(d.sites))
			if site <= previous {
				r.fail()
			}
			previous = site
			symbol := r.readIndex(len(d.symbols))
			if symbol == 0 {
				r.fail()
			}
			d.definitionOverrides[uint32(site)] = uint32(symbol) // #nosec G115 -- both are below table lengths.
		}
	}
	count := r.readCount(definitionBytes)
	d.defs = make(map[uint32]coordinate, count)
	previous := -1
	for range count {
		symbol := r.readIndex(len(d.symbols))
		if symbol <= previous {
			r.fail()
		}
		previous = symbol
		d.defs[uint32(symbol)] = r.readCoordinate(len(d.files)) // #nosec G115 -- below len(d.symbols).
	}
	d.postings = r.readBytes()
	d.refRows = r.readRows(len(d.symbols), len(d.postings))
	d.refCount = r.readInt()
	if r.err == nil && d.validPostings() != d.refCount {
		r.fail()
	}
	d.methods = r.readMethods()
	if r.err != nil {
		return nil
	}
	return d
}

func (r *artifactReader) readCoordinate(files int) coordinate {
	var result coordinate
	for i := range result {
		result[i] = r.readUint32()
	}
	if int64(result[0]) >= int64(files) {
		r.fail()
	}
	return result
}

// validPostings decodes every reference row as references does and returns
// the number of coordinates, or -1 if a row would make references panic or
// address a missing file.
func (d *denseFacts) validPostings() int {
	total := 0
	for _, run := range d.refRows {
		var current coordinate
		stream := d.postings[run.start:run.end]
		for len(stream) > 0 {
			for field := range current {
				delta, length := binary.Varint(stream)
				if length <= 0 {
					return -1
				}
				next := int64(current[field]) + delta
				if next < 0 || next > math.MaxUint32 {
					return -1
				}
				current[field] = uint32(next) // #nosec G115 -- next was checked against the uint32 range.
				stream = stream[length:]
			}
			if int64(current[0]) >= int64(len(d.files)) {
				return -1
			}
			total++
		}
	}
	return total
}

func (r *artifactReader) readRefusal() methodRefusal {
	value := r.readUint()
	if value > uint64(methodGenericFunctionSignature) {
		r.fail()
		return methodSupported
	}
	return methodRefusal(value)
}

func (r *artifactReader) readMethods() methodIndex {
	descriptors := make([]*methodDescriptor, r.readCount(descriptorBytes))
	for i := range descriptors {
		descriptors[i] = &methodDescriptor{id: r.readString(), fingerprint: r.readString(),
			tricky: r.readBool(), refusal: r.readRefusal()}
	}
	// A failed read returns index 0, which an empty table does not have.
	descriptor := func() *methodDescriptor {
		at := r.readIndex(len(descriptors))
		if r.err != nil {
			return nil
		}
		return descriptors[at]
	}
	receivers := make([]*receiverMethodSet, r.readCount(receiverBytes))
	for i := range receivers {
		receiver := &receiverMethodSet{}
		if count := r.readCount(1); count > 0 {
			receiver.methods = make([]*methodDescriptor, count)
			for j := range receiver.methods {
				method := descriptor()
				if method == nil || j > 0 && receiver.methods[j-1].id >= method.id {
					r.fail()
					return methodIndex{}
				}
				receiver.methods[j] = method
			}
		}
		flags := r.readUint()
		if flags&^receiverFlags != 0 {
			r.fail()
		}
		receiver.isInterface = flags&receiverInterface != 0
		receiver.searchCandidate = flags&receiverSearchCandidate != 0
		receiver.localOnly = flags&receiverLocalOnly != 0
		receiver.refusal = r.readRefusal()
		receivers[i] = receiver
	}
	readFacts := func() []methodFact {
		count := r.readCount(methodFactBytes)
		if count == 0 {
			return nil
		}
		result := make([]methodFact, count)
		for i := range result {
			result[i] = methodFact{symbol: r.readString(), descriptor: descriptor()}
			at := r.readIndex(len(receivers))
			if r.err != nil {
				return nil
			}
			result[i].receiver = receivers[at]
		}
		return result
	}
	facts := readFacts()
	memberships := readFacts()
	anonymousUses := readFacts()
	externalUses := readFacts()
	concreteUses := readFacts()
	// A query finds the uses of a method ID by binary search. A use it
	// missed would turn a refusal into an incomplete answer.
	for _, uses := range [][]methodFact{anonymousUses, externalUses, concreteUses} {
		if !slices.IsSortedFunc(uses, func(left, right methodFact) int {
			return cmp.Compare(left.descriptor.id, right.descriptor.id)
		}) {
			r.fail()
			return methodIndex{}
		}
	}
	return methodIndex{facts: facts, memberships: memberships, anonymousUses: anonymousUses, externalUses: externalUses,
		concreteUses: concreteUses}
}
