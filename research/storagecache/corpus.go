package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
)

type span [5]uint32

type artifact struct {
	Key     string
	Payload []byte
	Refs    map[string][]span
}

type manifest struct {
	Name string
	Keys []string
}

type dataset struct {
	Corpus, Revision, SHA256 string
	Artifacts                []artifact
	Manifests                []manifest
}

type corpusHeader struct {
	Type, Format, Corpus, Revision, Layout string
	Variants, Artifacts                    int
}

type corpusArtifact struct {
	Type    string          `json:"type"`
	Key     string          `json:"key"`
	Exports []byte          `json:"exports"`
	Facts   json.RawMessage `json:"facts"`
}

type corpusManifest struct {
	Type     string `json:"type"`
	Name     string `json:"name"`
	Packages []struct {
		ImportPath string `json:"importPath"`
		Key        string `json:"key"`
		Workspace  bool   `json:"workspace"`
	} `json:"packages"`
}

type denseFacts struct {
	Files         []string    `json:"Files"`
	Symbols       []string    `json:"Symbols"`
	ReferenceRows [][2]uint32 `json:"ReferenceRows"`
	References    [][5]uint32 `json:"References"`
	Postings      []byte      `json:"Postings"`
}

type refPlan struct {
	Symbol string `json:"symbol"`
	Count  int    `json:"count"`
	Digest string `json:"digest"`
}

type manifestPlan struct {
	Name   string `json:"name"`
	Count  int    `json:"count"`
	Digest string `json:"digest"`
}

type plan struct {
	Format       string         `json:"format"`
	Corpus       string         `json:"corpus"`
	Revision     string         `json:"revision"`
	CorpusSHA256 string         `json:"corpusSHA256"`
	Artifacts    []string       `json:"artifacts"`
	Ordinary     refPlan        `json:"ordinary"`
	Large        refPlan        `json:"large"`
	Manifests    []manifestPlan `json:"manifests"`
}

func readCorpus(path string) (dataset, error) {
	file, err := os.Open(path) // #nosec G304 -- the benchmark caller explicitly selects the corpus.
	if err != nil {
		return dataset{}, err
	}
	defer file.Close()
	hash := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(file, hash))
	scanner.Buffer(make([]byte, 64<<10), 256<<20)
	var result dataset
	var header corpusHeader
	line := 0
	for scanner.Scan() {
		line++
		raw := slices.Clone(scanner.Bytes())
		var kind struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &kind); err != nil {
			return dataset{}, fmt.Errorf("decode corpus line %d: %w", line, err)
		}
		switch kind.Type {
		case "header":
			if line != 1 || json.Unmarshal(raw, &header) != nil || header.Format != "goplsd-semantic-artifacts-v1" || header.Layout != "postings" {
				return dataset{}, errors.New("unsupported corpus header")
			}
			result.Corpus, result.Revision = header.Corpus, header.Revision
		case "artifact":
			var value corpusArtifact
			if err := json.Unmarshal(raw, &value); err != nil || value.Key == "" {
				return dataset{}, errors.Join(err, errors.New("invalid artifact record"))
			}
			refs, err := decodeFacts(value.Facts)
			if err != nil {
				return dataset{}, fmt.Errorf("decode artifact %s: %w", value.Key, err)
			}
			result.Artifacts = append(result.Artifacts, artifact{value.Key, raw, refs})
		case "manifest":
			var value corpusManifest
			if err := json.Unmarshal(raw, &value); err != nil || value.Name == "" {
				return dataset{}, errors.Join(err, errors.New("invalid manifest record"))
			}
			keys := make([]string, 0, len(value.Packages))
			for _, pkg := range value.Packages {
				keys = append(keys, pkg.Key)
			}
			result.Manifests = append(result.Manifests, manifest{value.Name, keys})
		default:
			return dataset{}, fmt.Errorf("unknown corpus record %q", kind.Type)
		}
	}
	if err := scanner.Err(); err != nil {
		return dataset{}, err
	}
	result.SHA256 = hex.EncodeToString(hash.Sum(nil))
	if result.Corpus == "" || len(result.Artifacts) != header.Artifacts || len(result.Manifests) != header.Variants {
		return dataset{}, errors.New("incomplete corpus")
	}
	return result, nil
}

func decodeFacts(raw []byte) (map[string][]span, error) {
	if bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var facts denseFacts
	if err := json.Unmarshal(raw, &facts); err != nil {
		return nil, err
	}
	if len(facts.Symbols) != len(facts.ReferenceRows) {
		return nil, errors.New("symbol/reference-row mismatch")
	}
	result := make(map[string][]span)
	for id, row := range facts.ReferenceRows {
		if row[0] == row[1] || id == 0 || facts.Symbols[id] == "" {
			continue
		}
		var refs []span
		if len(facts.Postings) > 0 {
			if row[0] > row[1] || int(row[1]) > len(facts.Postings) {
				return nil, errors.New("invalid postings row")
			}
			stream := facts.Postings[row[0]:row[1]]
			var current span
			for len(stream) > 0 {
				for field := range current {
					delta, length := binary.Varint(stream)
					if length <= 0 {
						return nil, errors.New("invalid posting varint")
					}
					current[field] = uint32(int64(current[field]) + delta) // #nosec G115 -- reverses validated uint32 deltas.
					stream = stream[length:]
				}
				refs = append(refs, current)
			}
		} else {
			if row[0] > row[1] || int(row[1]) > len(facts.References) {
				return nil, errors.New("invalid reference row")
			}
			for _, value := range facts.References[row[0]:row[1]] {
				refs = append(refs, span(value))
			}
		}
		result[facts.Symbols[id]] = refs
	}
	return result, nil
}

func makePlan(data dataset) (plan, error) {
	if len(data.Artifacts) == 0 {
		return plan{}, errors.New("empty artifact corpus")
	}
	bySize := slices.Clone(data.Artifacts)
	sort.Slice(bySize, func(i, j int) bool { return len(bySize[i].Payload) < len(bySize[j].Payload) })
	selected := make([]string, 0, 12)
	for i := 0; i < 12 && i < len(bySize); i++ {
		at := i * (len(bySize) - 1) / max(1, min(11, len(bySize)-1))
		selected = append(selected, bySize[at].Key)
	}
	aggregated := make(map[string][]span)
	for _, artifact := range data.Artifacts {
		for symbol, refs := range artifact.Refs {
			aggregated[symbol] = append(aggregated[symbol], refs...)
		}
	}
	type candidate struct {
		symbol string
		refs   []span
	}
	values := make([]candidate, 0, len(aggregated))
	for symbol, refs := range aggregated {
		if len(refs) > 0 {
			values = append(values, candidate{symbol, refs})
		}
	}
	if len(values) == 0 {
		return plan{}, errors.New("corpus has no reference lists")
	}
	sort.Slice(values, func(i, j int) bool {
		if len(values[i].refs) == len(values[j].refs) {
			return values[i].symbol < values[j].symbol
		}
		return len(values[i].refs) < len(values[j].refs)
	})
	ordinary := values[len(values)/2]
	for _, value := range values {
		if len(value.refs) >= 8 && len(value.refs) <= 64 {
			ordinary = value
			break
		}
	}
	large := values[len(values)-1]
	manifests := make([]manifestPlan, 0, len(data.Manifests))
	for _, value := range data.Manifests {
		manifests = append(manifests, manifestPlan{value.Name, len(value.Keys), manifestDigest(value.Keys)})
	}
	return plan{
		Format: "goplsd-storage-plan-v1", Corpus: data.Corpus, Revision: data.Revision,
		CorpusSHA256: data.SHA256, Artifacts: selected,
		Ordinary: refPlan{ordinary.symbol, len(ordinary.refs), refsDigest(ordinary.refs)},
		Large:    refPlan{large.symbol, len(large.refs), refsDigest(large.refs)}, Manifests: manifests,
	}, nil
}

func manifestDigest(keys []string) string {
	values := slices.Clone(keys)
	slices.Sort(values)
	hash := sha256.New()
	for _, value := range values {
		hash.Write([]byte(value))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func refsDigest(refs []span) string {
	values := slices.Clone(refs)
	slices.SortFunc(values, func(a, b span) int { return bytes.Compare(spanBytes(a), spanBytes(b)) })
	hash := sha256.New()
	for _, value := range values {
		hash.Write(spanBytes(value))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func spanBytes(value span) []byte {
	var raw [20]byte
	for i, field := range value {
		binary.LittleEndian.PutUint32(raw[i*4:], field)
	}
	return raw[:]
}

func referencesFromPayload(payload []byte, symbol string) ([]span, error) {
	var value corpusArtifact
	if err := json.Unmarshal(payload, &value); err != nil {
		return nil, err
	}
	refs, err := decodeFacts(value.Facts)
	if err != nil {
		return nil, err
	}
	return refs[symbol], nil
}
