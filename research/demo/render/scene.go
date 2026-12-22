package main

import (
	"fmt"
	"image/color"
	"math"
	"strconv"
	"strings"
)

const (
	screenWidth, screenHeight = 1920, 1080

	margin    = 40.0
	halfWidth = 900.0
	gutter    = 40.0

	introSeconds   = 5.0
	holdSeconds    = 1.5
	summarySeconds = 14.0
	flashSeconds   = 0.35
)

func rgb(value uint32) color.NRGBA {
	return color.NRGBA{R: uint8(value >> 16), G: uint8(value >> 8), B: uint8(value), A: 255}
}

func mix(a, b color.NRGBA, share float64) color.NRGBA {
	share = min(1, max(0, share))
	blend := func(x, y uint8) uint8 { return uint8(math.Round(float64(x) + (float64(y)-float64(x))*share)) }
	return color.NRGBA{R: blend(a.R, b.R), G: blend(a.G, b.G), B: blend(a.B, b.B), A: 255}
}

var (
	page     = rgb(0xeef1f4)
	surface  = rgb(0xffffff)
	ink      = rgb(0x191919)
	muted    = rgb(0x5c646d)
	grid     = rgb(0xdfe4e9)
	empty    = rgb(0xe3e8ed)
	critical = rgb(0xc42f30)
	good     = rgb(0x006c10)
)

// look is how one arm appears. The colors follow the arm on every screen.
type look struct {
	title, mode string
	tint, soft  color.NRGBA
}

func (f *film) look(a *arm) look {
	if a.Name == "goplsd" {
		version := a.Build.Version
		if len(a.Build.Revision) >= 8 {
			version = a.Build.Revision[:8]
		}
		return look{title: "goplsd", mode: "one service, build " + version + ", mcp --indexed", tint: rgb(0x257de0), soft: rgb(0xd3e5f9)}
	}
	return look{title: "Shared gopls", mode: "one gopls " + a.Build.Version + " daemon for all worktrees", tint: rgb(0xf47230), soft: rgb(0xfde3d6)}
}

// scene maps a moment of the video to the shared clock of both runs.
type scene struct {
	film  *film
	speed float64
}

func (s *scene) replaySeconds() float64 { return s.film.end / s.speed }
func (s *scene) seconds() float64 {
	return introSeconds + s.replaySeconds() + holdSeconds + summarySeconds
}

// moment is the measured time that both sides show at one second of the video.
func (s *scene) moment(at float64) float64 {
	return min(s.film.end, max(0, at-introSeconds)*s.speed)
}

func (s *scene) draw(c *canvas, at float64) {
	c.clear(page)
	if at >= introSeconds+s.replaySeconds()+holdSeconds {
		s.summary(c)
		return
	}
	if at < introSeconds {
		s.intro(c)
		return
	}
	now := s.moment(at)
	for index, a := range s.film.Arms {
		s.half(c, margin+float64(index)*(halfWidth+gutter), a, now)
	}
	s.race(c, now)
}

func clock(seconds float64) string {
	tenths := int(math.Floor(seconds*10 + 1e-6))
	return fmt.Sprintf("%d:%02d.%d", tenths/600, tenths/10%60, tenths%10)
}

func group(value int) string {
	digits := strconv.Itoa(value)
	for index := len(digits) - 3; index > 0; index -= 3 {
		digits = digits[:index] + "," + digits[index:]
	}
	return digits
}

func duration(ms float64) string {
	switch {
	case ms >= 10000:
		return fmt.Sprintf("%.0f s", ms/1000)
	case ms >= 1000:
		return fmt.Sprintf("%.1f s", ms/1000)
	case ms >= 100:
		return fmt.Sprintf("%.0f ms", ms)
	default:
		return fmt.Sprintf("%.1f ms", ms)
	}
}

func gib(bytes float64) (string, string) {
	if bytes < 1<<30 {
		return fmt.Sprintf("%.0f", bytes/(1<<20)), "MiB"
	}
	return fmt.Sprintf("%.2f", bytes/(1<<30)), "GiB"
}

func join(value, unit string) string { return value + " " + unit }

func (s *scene) half(c *canvas, x float64, a *arm, now float64) {
	style := s.film.look(a)
	c.box(x, 34, 12, 58, 3, style.tint)
	c.text(x+28, 68, bold, 40, ink, left, style.title)
	c.text(x+28, 96, regular, 20, muted, left, style.mode)
	shown, state := a.clock(now)
	tone := ink
	switch state {
	case "running":
		tone = muted
	case "finished":
	default:
		tone = critical
	}
	c.text(x+halfWidth, 70, monoBold, 44, ink, right, clock(shown))
	joined := 0
	for _, tree := range a.trees {
		if tree.ready >= 0 && now >= tree.ready {
			joined++
		}
	}
	c.text(x+halfWidth, 96, medium, 20, tone, right, fmt.Sprintf("%s, %d of %d worktrees", state, joined, s.film.Trees))

	s.tiles(c, x, 116, a, style, now)
	s.operation(c, x, 346, a, now)
	current := a.sampleAt(min(now, a.End))
	s.levels(c, x, 372, 440, "Memory", s.film.memory, a, style, now, func(p *sample) float64 { return p.Memory }, gib)
	s.levels(c, x+460, 372, 440, "Processor", s.film.cores, a, style, now, func(p *sample) float64 { return p.Cores },
		func(v float64) (string, string) { return fmt.Sprintf("%.1f", v), "cores" })
	s.answerTimes(c, x, 598, a, style, now)
	s.numbers(c, x, 826, a, current, now)
}

func (s *scene) tiles(c *canvas, x, y float64, a *arm, style look, now float64) {
	const across, gap, height = 8, 10.0, 94.0
	width := (halfWidth - gap*(across-1)) / across
	for number := 1; number <= s.film.Trees; number++ {
		column, row := (number-1)%across, (number-1)/across
		left0, top := x+float64(column)*(width+gap), y+float64(row)*(height+gap)
		label := fmt.Sprintf("%02d", number)
		tree := a.trees[number]
		if tree == nil || now < tree.attach {
			c.frame(left0, top, width, height, 8, 2, empty)
			c.text(left0+12, top+30, medium, 20, mix(page, muted, .55), left, label)
			continue
		}
		answers := a.answers[number]
		last := before(len(answers), func(i int) float64 { return answers[i].End }, now)
		if tree.ready < 0 || now < tree.ready {
			c.box(left0, top, width, height, 8, surface)
			c.frame(left0, top, width, height, 8, 2, style.tint)
			c.text(left0+12, top+30, medium, 20, ink, left, label)
			if tree.refused >= 0 && now >= tree.refused {
				c.text(left0+12, top+height-14, medium, 17, critical, left, "failed")
				continue
			}
			c.text(left0+12, top+height-14, regular, 17, muted, left, "loading")
			continue
		}
		fill := surface
		if last > 0 {
			// A tile lights up when its agent receives an answer.
			fill = mix(style.soft, surface, (now-answers[last-1].End)/s.speed/flashSeconds)
		}
		c.box(left0, top, width, height, 8, fill)
		c.text(left0+12, top+30, medium, 20, ink, left, label)
		if last < len(answers) && now >= answers[last].Start && now-answers[last].Start > .1 {
			c.text(left0+width-10, top+30, mono, 16, muted, right, fmt.Sprintf("%.1fs", now-answers[last].Start))
		}
		variant := ""
		for _, edit := range tree.edits {
			if now >= edit.End {
				variant = edit.Variant
			}
		}
		for _, t := range answers[:last] {
			if t.Variant != "identical" && variant == "" {
				variant = t.Variant
			}
		}
		if variant != "" {
			c.box(left0+10, top+42, width-20, 4, 2, ink)
			c.text(left0+12, top+height-32, medium, 17, ink, left, variant+" edit")
		}
		c.text(left0+12, top+height-12, regular, 17, muted, left, group(last))
	}
}

func (s *scene) operation(c *canvas, x, y float64, a *arm, now float64) {
	var current *task
	for index := a.done(now) - 1; index >= 0; index-- {
		if a.finished[index].Kind != "start" {
			current = a.finished[index]
			break
		}
	}
	if current == nil {
		c.text(x, y, regular, 20, muted, left, "The service starts.")
		return
	}
	where := fmt.Sprintf("Worktree %02d", current.Tree)
	switch current.Kind {
	case "attach":
		c.text(x, y, regular, 20, muted, left, where+" joins.")
	case "edit":
		c.text(x, y, regular, 20, muted, left, where+" saves an edit: "+s.film.Variants[current.Variant]+".")
	default:
		text := fmt.Sprintf("%s asks who uses %s:", where, s.film.Probes[current.Probe])
		c.text(x, y, regular, 20, muted, left, text)
		offset := x + c.width(regular, 20, text+" ")
		if current.Outcome == "ok" {
			c.text(offset, y, medium, 20, ink, left, fmt.Sprintf("%d places in %s", current.Count, duration(current.MS)))
			return
		}
		c.text(offset, y, medium, 20, critical, left, current.Outcome)
	}
}

func (s *scene) panel(c *canvas, x, y, w, h float64, title string) {
	c.box(x, y, w, h, 10, surface)
	c.text(x+18, y+34, medium, 20, muted, left, title)
}

func (s *scene) levels(c *canvas, x, y, w float64, title string, top float64, a *arm, style look, now float64, value func(*sample) float64, format func(float64) (string, string)) {
	const height = 210.0
	s.panel(c, x, y, w, height, title)
	x0, x1, y0, y1 := x+18, x+w-18, y+96, y+height-16
	scale := func(v float64) float64 { return y1 - v/max(top, 1e-9)*(y1-y0) }
	c.box(x0, y0-1, x1-x0, 1, 0, grid)
	c.box(x0, y1, x1-x0, 1, 0, grid)
	number, unit := format(top)
	c.text(x1, y0-7, regular, 16, muted, right, join(number, unit))
	limit := min(now, a.End)
	count := before(len(a.Samples), func(i int) float64 { return a.Samples[i].T }, limit)
	if count == 0 {
		c.text(x+18, y+78, bold, 38, muted, left, "n/a")
		return
	}
	points := make([]point, 0, count+1)
	for index := range a.Samples[:count] {
		p := &a.Samples[index]
		points = append(points, point{x0 + p.T/s.film.end*(x1-x0), scale(value(p))})
	}
	last := points[len(points)-1]
	points = append(points, point{x0 + limit/s.film.end*(x1-x0), last.y})
	c.area(points, y1, style.soft)
	c.line(points, 2.5, style.tint)
	c.dot(points[len(points)-1].x, last.y, 5, style.tint)
	number, unit = format(value(&a.Samples[count-1]))
	c.text(x+18, y+78, bold, 38, ink, left, number)
	c.text(x+26+c.width(bold, 38, number), y+78, regular, 20, muted, left, unit)
}

func (s *scene) answerTimes(c *canvas, x, y float64, a *arm, style look, now float64) {
	const height = 210.0
	s.panel(c, x, y, halfWidth, height, "Time to each answer")
	x0, x1, y0, y1 := x+88, x+halfWidth-18, y+52, y+height-18
	low, high := 0.0, math.Log10(max(1000, s.slowest()))
	scale := func(ms float64) float64 { return y1 - (math.Log10(max(1, ms))-low)/(high-low)*(y1-y0) }
	for _, mark := range []struct {
		ms   float64
		text string
	}{{1, "1 ms"}, {10, "10 ms"}, {100, "0.1 s"}, {1000, "1 s"}, {10000, "10 s"}} {
		if math.Log10(mark.ms) > high+1e-9 {
			continue
		}
		c.box(x0, scale(mark.ms), x1-x0, 1, 0, grid)
		c.text(x0-10, scale(mark.ms)+6, regular, 16, muted, right, mark.text)
	}
	done := a.finished[:a.done(now)]
	recent := make([]float64, 0, 64)
	for _, t := range done {
		if t.Kind != "query" {
			continue
		}
		px := x0 + t.End/s.film.end*(x1-x0)
		if t.Outcome != "ok" {
			c.box(px-4, scale(t.MS)-4, 8, 8, 0, critical)
			continue
		}
		c.box(px-1.5, scale(t.MS)-1.5, 3, 3, 0, style.tint)
		if t.End > now-2 {
			recent = append(recent, t.MS)
		}
	}
	if len(recent) > 0 {
		c.text(x+halfWidth-18, y+36, bold, 28, ink, right, duration(middle(recent)))
		c.text(x+halfWidth-28-c.width(bold, 28, duration(middle(recent))), y+34, regular, 18, muted, right, "median of the last 2 s")
	}
}

func (s *scene) slowest() float64 {
	slow := 0.0
	for _, a := range s.film.Arms {
		for _, t := range a.finished {
			if t.Kind == "query" {
				slow = max(slow, t.MS)
			}
		}
	}
	return slow
}

func middle(values []float64) float64 {
	ordered := append([]float64(nil), values...)
	for i := 1; i < len(ordered); i++ {
		for j := i; j > 0 && ordered[j] < ordered[j-1]; j-- {
			ordered[j], ordered[j-1] = ordered[j-1], ordered[j]
		}
	}
	return ordered[(len(ordered)-1)/2]
}

func (s *scene) numbers(c *canvas, x, y float64, a *arm, current *sample, now float64) {
	answered, second := 0, 0
	for _, t := range a.finished[:a.done(now)] {
		if t.Kind == "query" && t.Outcome == "ok" {
			answered++
			if t.End > min(now, a.End)-1 {
				second++
			}
		}
	}
	files, disk := "n/a", "n/a"
	if current != nil {
		files, disk = group(int(current.Files)), fmt.Sprintf("%.1f / %.1f", current.Read/(1<<20), current.Written/(1<<20))
	}
	failed := a.failures(now)
	tone := ink
	if failed > 0 {
		tone = critical
	}
	for index, item := range []struct {
		value, label string
		tone         color.NRGBA
	}{{group(second), "answers in the last second", ink}, {files, "open files", ink}, {disk, "disk MiB/s, read / written", ink}, {group(failed), "wrong or failed", tone}} {
		left0 := x + float64(index)*halfWidth/4
		c.text(left0, y+26, bold, 28, item.tone, left, item.value)
		c.text(left0, y+50, regular, 17, muted, left, item.label)
	}
}

// race shows both runs on one track. Every chapter has the same width, whatever its number of tasks.
func (s *scene) race(c *canvas, now float64) {
	const top, height = 894.0, 162.0
	c.box(margin, top, screenWidth-2*margin, height, 10, surface)
	x0, x1 := margin+190, screenWidth-margin-190
	width := (x1 - x0) / float64(len(s.film.Stages))
	for index, st := range s.film.Stages {
		begin := x0 + float64(index)*width
		c.text(begin+4, top+36, medium, 18, ink, left, st.Title)
		for row, a := range s.film.Arms {
			y := top + 54 + float64(row)*46
			style := s.film.look(a)
			c.box(begin+4, y, width-8, 30, 4, empty)
			if share := float64(a.stageDone(st.ID, now)) / float64(max(1, st.Tasks)); share > 0 {
				c.box(begin+4, y, (width-8)*min(1, share), 30, 4, style.tint)
			}
		}
	}
	for row, a := range s.film.Arms {
		y := top + 54 + float64(row)*46
		c.text(margin+18, y+22, medium, 20, ink, left, s.film.look(a).title)
		c.text(screenWidth-margin-18, y+22, mono, 18, muted, right, fmt.Sprintf("%s/%s", group(a.done(now)), group(s.film.Tasks)))
	}
	pace := "real time"
	if s.speed != 1 {
		pace = strconv.FormatFloat(s.speed, 'g', -1, 64) + "x speed, both sides"
	}
	c.text(screenWidth-margin-18, top+36, regular, 18, muted, right, pace)
}

// intro keeps the two headings where the replay has them, so the sides are known before it starts.
func (s *scene) intro(c *canvas) {
	f := s.film
	for index, a := range f.Arms {
		style, x := f.look(a), margin+float64(index)*(halfWidth+gutter)
		c.box(x, 34, 12, 58, 3, style.tint)
		c.text(x+28, 68, bold, 40, ink, left, style.title)
		c.text(x+28, 96, regular, 20, muted, left, style.mode)
	}
	size := 76.0
	for c.width(bold, size, f.Title) > screenWidth-2*margin-160 {
		size -= 2
	}
	c.text(margin+80, 420, bold, size, ink, left, f.Title)
	for index, line := range []string{
		fmt.Sprintf("Up to %d git worktrees, each with its own agent. The agents ask which code uses a symbol.", f.Trees),
		"Both sides do the same work on the same Mac. They ran one after the other.",
		"One clock drives both sides. Less memory, less processor use and shorter times are better.",
	} {
		c.text(margin+80, 520+float64(index)*56, regular, 32, ink, left, line)
	}
	c.text(margin+80, 760, regular, 24, muted, left, strings.Join([]string{f.Host.CPU, fmt.Sprintf("%d GiB", f.Host.Memory>>30), "macOS " + f.Host.MacOS, f.Go}, ", "))
}
