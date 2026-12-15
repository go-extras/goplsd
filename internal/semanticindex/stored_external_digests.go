package semanticindex

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"math"

	"github.com/go-extras/goplsd/internal/watch"
)

const storedExternalDigestsPrefix = "goplsd graph and restart digests 1\x00"
const storedExternalDigestsHeader = len(storedExternalDigestsPrefix) + sha256.Size + 8
const maxStoredExternalDigests = storedExternalDigestsHeader + sha256.Size + maxRetainedGraph + maxRetainedExternalInputs

type storedExternalDigests struct {
	scope [sha256.Size]byte
	files int
	data  []byte
}

func (d storedExternalDigests) restore(maxFiles int) watch.Snapshot {
	snapshot, err := restoreExternalInputs(d.data, &externalWitness{maxFiles: maxFiles, inputFiles: d.files})
	if err != nil {
		return watch.Snapshot{}
	}
	return snapshot
}

func recordStoredGraphDigests(graph []byte, witness *externalWitness) []byte {
	if witness == nil || witness.restartScope == ([sha256.Size]byte{}) || witness.inputAliases ||
		witness.inputFiles <= 0 || witness.inputFiles > math.MaxInt32 || len(witness.inputs) == 0 ||
		len(witness.inputs) > maxRetainedExternalInputs || len(graph) == 0 || len(graph) > maxRetainedGraph {
		return graph
	}
	data := make([]byte, 0, storedExternalDigestsHeader+len(graph)+len(witness.inputs)+sha256.Size)
	data = append(data, storedExternalDigestsPrefix...)
	data = append(data, witness.restartScope[:]...)
	// #nosec G115 -- The number of files is positive and bounded above by MaxInt32.
	data = binary.BigEndian.AppendUint32(data, uint32(witness.inputFiles))
	// #nosec G115 -- The graph length is bounded above by maxRetainedGraph.
	data = binary.BigEndian.AppendUint32(data, uint32(len(graph)))
	data = append(data, graph...)
	data = append(data, witness.inputs...)
	sum := sha256.Sum256(data)
	return append(data, sum[:]...)
}

func splitStoredGraphDigests(data []byte) ([]byte, storedExternalDigests) {
	var saved storedExternalDigests
	if !bytes.HasPrefix(data, []byte(storedExternalDigestsPrefix)) {
		return data, saved
	}
	if len(data) <= storedExternalDigestsHeader+sha256.Size || len(data) > maxStoredExternalDigests {
		return nil, saved
	}
	payload := data[:len(data)-sha256.Size]
	sum := sha256.Sum256(payload)
	if !bytes.Equal(sum[:], data[len(payload):]) {
		return nil, saved
	}
	// #nosec G602 -- The length guard requires a complete header before the checksum.
	files := binary.BigEndian.Uint32(payload[storedExternalDigestsHeader-8:])
	// #nosec G602 -- The length guard requires a complete header before the checksum.
	graphLen := binary.BigEndian.Uint32(payload[storedExternalDigestsHeader-4:])
	if files == 0 || files > math.MaxInt32 || graphLen == 0 || graphLen > maxRetainedGraph ||
		len(payload)-storedExternalDigestsHeader <= int(graphLen) ||
		len(payload)-storedExternalDigestsHeader-int(graphLen) > maxRetainedExternalInputs {
		return nil, saved
	}
	// #nosec G602 -- The checked header contains the prefix and scope digest.
	copy(saved.scope[:], payload[len(storedExternalDigestsPrefix):])
	saved.files = int(files)
	graphEnd := storedExternalDigestsHeader + int(graphLen)
	saved.data = payload[graphEnd:]
	// #nosec G602 -- The validated graph length fits in the payload after the header.
	return payload[storedExternalDigestsHeader:graphEnd], saved
}
