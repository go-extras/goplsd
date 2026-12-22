package main

import (
	"fmt"
	"image/color"
	"math"
)

type compared struct {
	key, title string
	format     func(float64) string
}

func (s *scene) summary(c *canvas) {
	f := s.film
	c.text(margin, 84, bold, 48, ink, left, fmt.Sprintf("%d worktrees, %s tasks on each side", f.Trees, group(f.Tasks)))
	pairs := "One measured pair"
	if f.Summary.Pairs > 1 {
		pairs = fmt.Sprintf("Medians of %d measured pairs; the thin line is the range. The replay showed pair %d", f.Summary.Pairs, f.Summary.ShownPair)
	}
	c.text(margin, 122, regular, 22, muted, left, pairs)

	memory := func(v float64) string { return join(gib(v)) }
	rows := []compared{
		{"seconds", "Whole scenario", func(v float64) string { return clock(v) }},
		{"cpuSeconds", "Processor time", func(v float64) string { return fmt.Sprintf("%.0f s", v) }},
		{"peakFootprintBytes", "Peak memory", memory},
		{"answersP50Ms", "Median answer", duration},
		{"answersP95Ms", "95% of answers within", duration},
		{"peakDescriptors", "Most open files", func(v float64) string { return group(int(v)) }},
	}
	const top, height = 160.0, 124.0
	for index, row := range rows {
		s.bars(c, margin, top+float64(index)*height, row)
	}
	s.curve(c, 1000, top, 880, 356, "Memory by number of worktrees", func(g growth) *float64 { return g.Footprint }, memory)
	s.curve(c, 1000, top+380, 880, 356, "Time until a new worktree has its first answer", func(g growth) *float64 { return g.FirstAnswerMS }, duration)
	s.correctness(c, 926)
}

func (s *scene) bars(c *canvas, x, y float64, row compared) {
	const width, name = 900.0, 270.0
	c.box(x, y, width, 112, 10, surface)
	c.text(x+18, y+46, medium, 22, ink, left, row.title)
	values := s.film.Summary.Values[row.key]
	first, second := values[s.film.Arms[0].Name], values[s.film.Arms[1].Name]
	if first == nil || second == nil {
		c.text(x+18, y+80, regular, 20, muted, left, "not measured")
		return
	}
	if ratio := s.film.Summary.Ratios[row.key]; ratio != nil && ratio.Median > 0 {
		text, tone := verdict(ratio.Median)
		c.text(x+18, y+80, medium, 20, tone, left, text)
	}
	limit := max(first.Max, second.Max)
	const room = width - name - 170
	for index, value := range []*spread{first, second} {
		style, line := s.film.look(s.film.Arms[index]), y+18+float64(index)*42
		length := value.Median / limit * room
		c.box(x+name, line, max(3, length), 32, 4, style.tint)
		end := length
		if value.Count > 1 {
			low, high := value.Min/limit*room, value.Max/limit*room
			c.box(x+name+low, line+15, max(1, high-low), 2, 0, ink)
			end = max(end, high)
		}
		c.text(x+name+end+12, line+24, medium, 22, ink, left, row.format(value.Median))
	}
}

// verdict states a ratio of goplsd to shared gopls in words. A larger value is worse in every row.
func verdict(ratio float64) (string, color.NRGBA) {
	switch {
	case ratio <= .95:
		return fmt.Sprintf("goplsd %.0f%% less", 100-100*ratio), good
	case ratio < 1.05:
		return "about the same", muted
	case ratio < 2:
		return fmt.Sprintf("goplsd %.0f%% more", 100*ratio-100), critical
	default:
		return fmt.Sprintf("goplsd %.1f times as much", ratio), critical
	}
}

func (s *scene) curve(c *canvas, x, y, w, h float64, title string, value func(growth) *float64, format func(float64) string) {
	c.box(x, y, w, h, 10, surface)
	c.text(x+18, y+36, medium, 22, ink, left, title)
	x0, x1, y0, y1 := x+110, x+w-210, y+68, y+h-46
	top := 0.0
	for _, rows := range s.film.Summary.Growth {
		for _, row := range rows {
			if v := value(row); v != nil {
				top = max(top, *v)
			}
		}
	}
	if top == 0 {
		c.text(x+18, y+h/2, regular, 20, muted, left, "not measured")
		return
	}
	for _, share := range []float64{0, .5, 1} {
		line := y1 - share*(y1-y0)
		c.box(x0, line, x1-x0, 1, 0, grid)
		if share > 0 {
			c.text(x0-12, line+6, regular, 17, muted, right, format(top*share))
		}
	}
	place := func(number int) float64 {
		return x0 + float64(number-1)/float64(max(1, s.film.Trees-1))*(x1-x0)
	}
	for number := 1; number <= s.film.Trees; number++ {
		if number == 1 || number%2 == 0 {
			c.text(place(number), y1+26, regular, 17, muted, center, fmt.Sprint(number))
		}
	}
	ends := [2]point{}
	labels := [2]string{}
	for index, a := range s.film.Arms {
		style, points := s.film.look(a), []point(nil)
		for _, row := range s.film.Summary.Growth[a.Name] {
			if v := value(row); v != nil {
				points = append(points, point{place(row.Worktrees), y1 - *v/top*(y1-y0)})
				labels[index] = format(*v)
			}
		}
		if len(points) == 0 {
			continue
		}
		c.line(points, 3, style.tint)
		for _, p := range points {
			c.dot(p.x, p.y, 6, surface)
			c.dot(p.x, p.y, 4.5, style.tint)
		}
		ends[index] = points[len(points)-1]
	}
	// Keep the two end labels apart when the curves meet.
	if gap := ends[1].y - ends[0].y; math.Abs(gap) < 56 {
		middle := (ends[0].y + ends[1].y) / 2
		direction := 1.0
		if gap < 0 {
			direction = -1
		}
		ends[0].y, ends[1].y = middle-28*direction, middle+28*direction
	}
	for index, a := range s.film.Arms {
		if labels[index] == "" {
			continue
		}
		c.text(x1+18, ends[index].y-2, medium, 20, ink, left, s.film.look(a).title)
		c.text(x1+18, ends[index].y+22, regular, 20, muted, left, labels[index])
	}
}

func (s *scene) correctness(c *canvas, y float64) {
	for index, a := range s.film.Arms {
		style, x := s.film.look(a), margin+float64(index)*(halfWidth+gutter)
		outcomes := s.film.Summary.Outcomes[a.Name]
		total := 0
		for _, count := range outcomes {
			total += count
		}
		c.box(x, y, halfWidth, 72, 10, surface)
		c.box(x+18, y+16, 10, 40, 3, style.tint)
		text, tone := fmt.Sprintf("%s: all %s tasks completed correctly", style.title, group(total)), ink
		if failed := total - outcomes["ok"]; failed > 0 {
			text, tone = fmt.Sprintf("%s: %s of %s tasks wrong or failed", style.title, group(failed), group(total)), critical
		}
		if failed := s.film.Summary.ControlFailures[a.Name]; failed > 0 {
			c.text(x+44, y+31, medium, 22, tone, left, text)
			c.text(x+44, y+58, medium, 19, critical, left, fmt.Sprintf("The cost of worktree %d is not shown: %s tasks of the control runs failed",
				s.film.Summary.Joining, group(failed)))
			continue
		}
		added := s.film.Summary.Added[a.Name]["identical"]
		if added["cpuSeconds"] == nil || added["footprintBytes"] == nil {
			c.text(x+44, y+45, medium, 24, tone, left, text)
			continue
		}
		c.text(x+44, y+31, medium, 22, tone, left, text)
		c.text(x+44, y+58, regular, 19, muted, left, fmt.Sprintf("Worktree %d beside %d busy ones adds %.1f s of processor time and %s of memory",
			s.film.Summary.Joining, s.film.Summary.Joining-1, added["cpuSeconds"].Median, join(gib(added["footprintBytes"].Median))))
	}
	f := s.film
	c.text(margin, y+116, regular, 20, muted, left, fmt.Sprintf("%s, %d GiB, macOS %s, %s, gopls %s without changes. Answers were checked against a separate gopls.",
		f.Host.CPU, f.Host.Memory>>30, f.Host.MacOS, f.Go, f.Arms[0].Build.Version))
}
