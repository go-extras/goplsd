package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sampleFilm has a slow shared arm with one wrong answer and a fast arm without failures.
func sampleFilm(t *testing.T) *film {
	t.Helper()
	arms := []*arm{}
	for _, side := range []struct {
		name, outcome string
		pace          float64
		wrong         int
	}{{"shared-gopls", "failed", 1, 5}, {"goplsd", "completed", .5, 0}} {
		a := &arm{Name: side.name, Outcome: side.outcome, End: 8 * side.pace, Build: build{Version: "v1.2.3", Revision: "0123456789"}}
		for index, kind := range []string{"start", "attach", "query", "attach", "query", "query", "edit", "query"} {
			item := task{ID: index + 1, Kind: kind, Stage: "grow", Tree: 1 + index/3%2, Probe: "p", Variant: "identical",
				Start: float64(index) * side.pace, End: float64(index+1) * side.pace, MS: 1000 * side.pace, Outcome: "ok", Count: 4}
			if index == side.wrong && side.wrong > 0 {
				item.Outcome = "wrong"
			}
			if kind == "edit" {
				item.Variant = "body"
			}
			a.Tasks = append(a.Tasks, item)
			a.Samples = append(a.Samples, sample{T: item.End, Cores: 1, Memory: float64(1+index) * (1 << 28), Files: new(40.0)})
		}
		arms = append(arms, a)
	}
	both := func(first, second float64) map[string]*spread {
		return map[string]*spread{"shared-gopls": {first, first * .9, first * 1.1, 5}, "goplsd": {second, second * .9, second * 1.1, 5}}
	}
	data, err := json.Marshal(&film{
		Title: "Two worktrees", Trees: 2, Tasks: 8, Stages: []stage{{ID: "grow", Title: "Grow", Tasks: 8}}, Arms: arms, Go: "go1",
		Probes: map[string]string{"p": "area.Square"}, Variants: map[string]string{"body": "a body"},
		Summary: summary{ShownPair: 1, Pairs: 5, Values: map[string]map[string]*spread{"seconds": both(8, 4)},
			Ratios: map[string]*spread{"seconds": {.5, .4, .6, 5}}, Outcomes: map[string]map[string]int{"shared-gopls": {"ok": 7, "wrong": 1}, "goplsd": {"ok": 8}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return loadBytes(t, data)
}

func loadBytes(t *testing.T, data []byte) *film {
	t.Helper()
	path := filepath.Join(t.TempDir(), "film.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := load(path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func drawn(t *testing.T, s *scene, times ...float64) *image.RGBA {
	t.Helper()
	c, err := newCanvas(screenWidth, screenHeight)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range times {
		s.draw(c, at)
	}
	return c.pixels
}

func count(picture *image.RGBA, area image.Rectangle, want color.NRGBA) int {
	found := 0
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			if p := picture.RGBAAt(x, y); p.R == want.R && p.G == want.G && p.B == want.B {
				found++
			}
		}
	}
	return found
}

func TestFrameDependsOnlyOnItsTime(t *testing.T) {
	s := &scene{film: sampleFilm(t), speed: 1}
	for _, at := range []float64{1, introSeconds + 3.2, s.seconds() - 1} {
		alone, after := drawn(t, s, at), drawn(t, s, introSeconds+6, 0, s.seconds()-2, at)
		if !bytes.Equal(alone.Pix, after.Pix) {
			t.Errorf("the frame at %.1f s depends on the frames before it", at)
		}
	}
	sums := map[[sha256.Size]byte]bool{}
	for _, workers := range []int{1, 3} {
		sum := sha256.New()
		if err := frames(s, sum, 300, 307, 60, workers); err != nil {
			t.Fatal(err)
		}
		sums[[sha256.Size]byte(sum.Sum(nil))] = true
	}
	if len(sums) != 1 {
		t.Error("the number of workers changes the frames")
	}
}

func TestBothSidesShareOneClock(t *testing.T) {
	s := &scene{film: sampleFilm(t), speed: 2}
	if got := s.moment(introSeconds + 3); got != 6 {
		t.Fatalf("moment = %v, want 6", got)
	}
	if got := s.moment(introSeconds + 100); got != 8 {
		t.Fatalf("the replay ends at %v, want the end of the slower side", got)
	}
	for index, want := range []struct {
		shown float64
		state string
		done  int
	}{{6, "running", 6}, {4, "finished", 8}} {
		a := s.film.Arms[index]
		if shown, state := a.clock(6); shown != want.shown || state != want.state || a.done(6) != want.done {
			t.Errorf("%s at 6 s: clock %v, %s, %d tasks", a.Name, shown, state, a.done(6))
		}
	}
	if shown, state := s.film.Arms[0].clock(8); shown != 8 || state != "failed" {
		t.Errorf("a failed run shows %v, %s", shown, state)
	}
}

func TestFailuresStayVisible(t *testing.T) {
	s := &scene{film: sampleFilm(t), speed: 1}
	first, second := image.Rect(0, 0, screenWidth/2, screenHeight), image.Rect(screenWidth/2, 0, screenWidth, screenHeight)
	if picture := drawn(t, s, introSeconds+5.5); count(picture, first, critical) != 0 {
		t.Error("a failure is visible before it happened")
	}
	for _, at := range []float64{introSeconds + 7.5, introSeconds + s.replaySeconds() + 1, s.seconds() - 1} {
		picture := drawn(t, s, at)
		if count(picture, first, critical) == 0 {
			t.Errorf("the wrong answer is not visible at %.1f s", at)
		}
		if found := count(picture, second, critical); found != 0 {
			t.Errorf("the side without failures has %d red pixels at %.1f s", found, at)
		}
	}
}

func TestTextLineFollowsTheEditedWorktree(t *testing.T) {
	a := &arm{Tasks: []task{
		{ID: 1, Kind: "query", Stage: "grow", End: 1},
		{ID: 2, Kind: "query", Stage: "diverge", Background: true, End: 2},
		{ID: 3, Kind: "edit", Stage: "diverge", End: 3},
		{ID: 4, Kind: "query", Stage: "diverge", End: 3.1},
		{ID: 5, Kind: "query", Stage: "diverge", Background: true, End: 6},
		{ID: 6, Kind: "query", Stage: "next", Background: true, End: 7},
	}}
	a.index()
	for _, test := range []struct {
		now  float64
		want int
	}{{1, 1}, {2, 2}, {3, 3}, {3.5, 3}, {4.5, 4}, {6, 4}, {7, 6}} {
		if got := a.narrated(test.now, 1); got == nil || got.ID != test.want {
			t.Errorf("at %v the line shows %+v, want task %d", test.now, got, test.want)
		}
	}
	if got := a.narrated(.5, 1); got != nil {
		t.Errorf("before the first task the line shows %+v", got)
	}
}

func TestFinalScreenNamesTheCostOfOneMoreWorktree(t *testing.T) {
	f := sampleFilm(t)
	s := &scene{film: f, speed: 1}
	last := introSeconds + s.replaySeconds() + holdSeconds + 1
	without := drawn(t, s, last)
	f.Summary.Joining, f.Summary.Added = 3, map[string]map[string]map[string]*spread{
		"goplsd": {"identical": {"cpuSeconds": {1.5, 1, 2, 3}, "footprintBytes": {1 << 25, 1 << 24, 1 << 26, 3}}}}
	if with := drawn(t, s, last); bytes.Equal(without.Pix, with.Pix) {
		t.Error("the final screen ignores the control runs")
	}
	area := image.Rect(screenWidth/2, 0, screenWidth, screenHeight)
	before := count(drawn(t, s, last), area, critical)
	f.Summary.ControlFailures = map[string]int{"goplsd": 2}
	if after := count(drawn(t, s, last), area, critical); after <= before {
		t.Error("the final screen hides the failures of the control runs")
	}
}

func TestUnknownFileCountIsNotZero(t *testing.T) {
	f := sampleFilm(t)
	s := &scene{film: f, speed: 1}
	pictures := map[[sha256.Size]byte]bool{}
	for _, files := range []*float64{nil, new(0.0), new(40.0)} {
		for _, a := range f.Arms {
			for index := range a.Samples {
				a.Samples[index].Files = files
			}
		}
		pictures[sha256.Sum256(drawn(t, s, introSeconds+3).Pix)] = true
	}
	if len(pictures) != 3 {
		t.Error("an unknown count, a zero and a known count look alike")
	}
}

func TestVerdictStatesTheDirection(t *testing.T) {
	for ratio, want := range map[float64]string{.45: "goplsd 55% less", .97: "about the same", 1: "about the same", 1.4: "goplsd 40% more", 3.14: "goplsd 3.1 times as much"} {
		text, tone := verdict(ratio)
		if text != want {
			t.Errorf("verdict(%v) = %q, want %q", ratio, text, want)
		}
		if (ratio > 1.05) != (tone == critical) {
			t.Errorf("verdict(%v) has the wrong color", ratio)
		}
	}
}

func TestLoadRefusesAnIncompleteFilm(t *testing.T) {
	path := filepath.Join(t.TempDir(), "film.json")
	for _, text := range []string{"", "{}", `{"arms":[{}],"trees":2,"stages":[{}]}`, `{"arms":[{},{}],"trees":17,"stages":[{}]}`} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := load(path); err == nil {
			t.Errorf("load accepted %s", strings.TrimSpace(text))
		}
	}
}
