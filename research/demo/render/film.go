package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
)

// The film data comes from scripts/demo_report.py. The renderer computes no measurement of its own.

type film struct {
	Title    string            `json:"title"`
	Trees    int               `json:"trees"`
	Tasks    int               `json:"tasks"`
	Stages   []stage           `json:"stages"`
	Probes   map[string]string `json:"probes"`
	Variants map[string]string `json:"variants"`
	Arms     []*arm            `json:"arms"`
	Summary  summary           `json:"summary"`
	Host     host              `json:"host"`
	Go       string            `json:"go"`

	end    float64
	memory float64
	cores  float64
}

type stage struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Tasks int    `json:"tasks"`
}

type host struct {
	Model  string `json:"model"`
	CPU    string `json:"cpu"`
	MacOS  string `json:"macOS"`
	Memory int64  `json:"memoryBytes"`
	Cores  int    `json:"logicalCPU"`
}

type build struct {
	Version  string `json:"version"`
	Revision string `json:"vcs.revision"`
}

type arm struct {
	Name    string             `json:"arm"`
	Tasks   []task             `json:"tasks"`
	Samples []sample           `json:"samples"`
	End     float64            `json:"end"`
	Outcome string             `json:"outcome"`
	Stages  map[string]float64 `json:"stages"`
	Build   build              `json:"build"`

	finished []*task         // by end
	answers  map[int][]*task // finished queries by tree
	trees    map[int]*tree
	counts   map[string][]float64 // ends of the tasks of a stage
}

type task struct {
	ID      int     `json:"id"`
	Kind    string  `json:"kind"`
	Stage   string  `json:"stage"`
	Tree    int     `json:"tree"`
	Probe   string  `json:"probe"`
	Variant string  `json:"variant"`
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	MS      float64 `json:"ms"`
	Outcome string  `json:"outcome"`
	Count   int     `json:"count"`
	// Background marks a request that keeps a worktree busy while another
	// one joins or saves an edit.
	Background bool `json:"background"`
}

type tree struct {
	attach, ready float64
	refused       float64 // when the attachment failed, or -1
	edits         []*task
}

type sample struct {
	T         float64  `json:"t"`
	Cores     float64  `json:"cores"`
	Memory    float64  `json:"memory"`
	Files     *float64 `json:"files"` // nil when the count is not known
	Processes int      `json:"processes"`
	Read      float64  `json:"read"`
	Written   float64  `json:"written"`
}

type spread struct {
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	Count  int     `json:"count"`
}

type growth struct {
	Worktrees     int      `json:"worktrees"`
	FirstAnswerMS *float64 `json:"firstAnswerMs"`
	Footprint     *float64 `json:"footprintBytes"`
}

type summary struct {
	ShownPair int                           `json:"shownPair"`
	Pairs     int                           `json:"pairs"`
	Values    map[string]map[string]*spread `json:"values"`
	Ratios    map[string]*spread            `json:"ratios"`
	Outcomes  map[string]map[string]int     `json:"outcomes"`
	Growth    map[string][]growth           `json:"growth"`
	// Added holds what one more worktree costs beside busy ones, by arm,
	// variant and metric. Joining is the number of that worktree.
	Joining int                                      `json:"joining"`
	Added   map[string]map[string]map[string]*spread `json:"added"`
	// ControlFailures counts the wrong or failed tasks of the runs behind Added.
	ControlFailures map[string]int `json:"controlFailures"`
}

func load(path string) (*film, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read film: %w", err)
	}
	f := &film{}
	if err := json.Unmarshal(data, f); err != nil {
		return nil, fmt.Errorf("decode film: %w", err)
	}
	if len(f.Arms) != 2 || f.Trees < 1 || f.Trees > 16 || len(f.Stages) == 0 {
		return nil, errors.New("the film needs two arms, one to sixteen worktrees and a scenario")
	}
	for _, a := range f.Arms {
		a.index()
		f.end = max(f.end, a.End)
		for _, s := range a.Samples {
			f.memory, f.cores = max(f.memory, s.Memory), max(f.cores, s.Cores)
		}
	}
	return f, nil
}

func (a *arm) index() {
	a.answers, a.trees, a.counts = map[int][]*task{}, map[int]*tree{}, map[string][]float64{}
	for number := range a.Tasks {
		t := &a.Tasks[number]
		a.finished = append(a.finished, t)
	}
	sort.SliceStable(a.finished, func(i, j int) bool { return a.finished[i].End < a.finished[j].End })
	for _, t := range a.finished {
		a.counts[t.Stage] = append(a.counts[t.Stage], t.End)
		switch t.Kind {
		case "attach":
			a.trees[t.Tree] = &tree{attach: t.Start, ready: -1, refused: -1}
			if t.Outcome != "ok" {
				a.trees[t.Tree].refused = t.End
			}
		case "edit":
			if at := a.trees[t.Tree]; at != nil {
				at.edits = append(at.edits, t)
			}
		case "query":
			// The first correct answer makes a worktree ready.
			if at := a.trees[t.Tree]; at != nil && at.ready < 0 && t.Outcome == "ok" {
				at.ready = t.End
			}
			a.answers[t.Tree] = append(a.answers[t.Tree], t)
		}
	}
}

// before counts the items whose key is at most now.
func before(count int, key func(int) float64, now float64) int {
	return sort.Search(count, func(i int) bool { return key(i) > now })
}

// clock returns the elapsed time of the arm, which stops at its recorded end, and its state.
func (a *arm) clock(now float64) (float64, string) {
	switch {
	case now < a.End:
		return now, "running"
	case a.Outcome == "completed":
		return a.End, "finished"
	default:
		return a.End, a.Outcome
	}
}

func (a *arm) done(now float64) int {
	return before(len(a.finished), func(i int) float64 { return a.finished[i].End }, now)
}

// narrated picks the task for the text line. A joining or edited worktree has
// priority over the requests that go on beside it in the same chapter, and a
// saved edit stays for hold seconds, because its answers follow at once.
func (a *arm) narrated(now, hold float64) *task {
	var latest, chosen *task
	for index := a.done(now) - 1; index >= 0; index-- {
		t := a.finished[index]
		if t.Kind == "start" {
			continue
		}
		if latest == nil {
			latest = t
		}
		if t.Stage != latest.Stage {
			break
		}
		if t.Kind == "edit" && t.End > now-hold {
			return t
		}
		if chosen == nil && !t.Background {
			chosen = t
		}
	}
	if chosen == nil {
		return latest
	}
	return chosen
}

func (a *arm) sampleAt(now float64) *sample {
	index := before(len(a.Samples), func(i int) float64 { return a.Samples[i].T }, now)
	if index == 0 {
		return nil
	}
	return &a.Samples[index-1]
}

func (a *arm) failures(now float64) int {
	failed := 0
	for _, t := range a.finished[:a.done(now)] {
		if t.Outcome != "ok" {
			failed++
		}
	}
	return failed
}

func (a *arm) stageDone(id string, now float64) int {
	ends := a.counts[id]
	return before(len(ends), func(i int) float64 { return ends[i] }, now)
}
