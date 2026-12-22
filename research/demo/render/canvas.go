package main

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/gomedium"
	"golang.org/x/image/font/gofont/gomono"
	"golang.org/x/image/font/gofont/gomonobold"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

type weight int

const (
	regular weight = iota
	medium
	bold
	mono
	monoBold
)

type align int

const (
	left align = iota
	center
	right
)

type faceKey struct {
	weight weight
	size   float64
}

type point struct{ x, y float64 }

// canvas draws one frame. It is not safe for concurrent use; every worker has its own.
type canvas struct {
	pixels *image.RGBA
	raster vector.Rasterizer
	fonts  map[weight]*opentype.Font
	faces  map[faceKey]font.Face
}

func newCanvas(width, height int) (*canvas, error) {
	c := &canvas{pixels: image.NewRGBA(image.Rect(0, 0, width, height)), fonts: map[weight]*opentype.Font{}, faces: map[faceKey]font.Face{}}
	for name, data := range map[weight][]byte{
		regular: goregular.TTF, medium: gomedium.TTF, bold: gobold.TTF, mono: gomono.TTF, monoBold: gomonobold.TTF,
	} {
		parsed, err := opentype.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("parse font: %w", err)
		}
		c.fonts[name] = parsed
	}
	return c, nil
}

func (c *canvas) face(w weight, size float64) font.Face {
	key := faceKey{w, size}
	if face, ok := c.faces[key]; ok {
		return face
	}
	face, err := opentype.NewFace(c.fonts[w], &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingNone})
	if err != nil {
		panic(err) // The fonts are compiled in and the options are constant.
	}
	c.faces[key] = face
	return face
}

func (c *canvas) clear(fill color.NRGBA) {
	draw.Draw(c.pixels, c.pixels.Bounds(), image.NewUniform(fill), image.Point{}, draw.Src)
}

func (c *canvas) width(w weight, size float64, text string) float64 {
	return float64(font.MeasureString(c.face(w, size), text)) / 64
}

// text places the baseline of a line at y.
func (c *canvas) text(x, y float64, w weight, size float64, fill color.NRGBA, a align, text string) {
	switch a {
	case center:
		x -= c.width(w, size, text) / 2
	case right:
		x -= c.width(w, size, text)
	case left:
	}
	drawer := font.Drawer{Dst: c.pixels, Src: image.NewUniform(fill), Face: c.face(w, size), Dot: fixed.Point26_6{X: fixed.Int26_6(math.Round(x * 64)), Y: fixed.Int26_6(math.Round(y * 64))}}
	drawer.DrawString(text)
}

// fill rasterizes closed outlines inside a box with the nonzero winding rule.
func (c *canvas) fill(x0, y0, x1, y1 float64, tint color.NRGBA, outline func(at func(x, y float64) (float32, float32))) {
	box := image.Rect(int(math.Floor(x0)), int(math.Floor(y0)), int(math.Ceil(x1)), int(math.Ceil(y1))).Intersect(c.pixels.Bounds())
	if box.Empty() {
		return
	}
	c.raster.Reset(box.Dx(), box.Dy())
	outline(func(x, y float64) (float32, float32) {
		return float32(x - float64(box.Min.X)), float32(y - float64(box.Min.Y))
	})
	c.raster.Draw(c.pixels, box, image.NewUniform(tint), image.Point{})
}

func (c *canvas) roundedPath(at func(x, y float64) (float32, float32), x, y, w, h, r float64) {
	const k = 0.5522847498
	r = min(r, w/2, h/2)
	move := func(px, py float64) { ax, ay := at(px, py); c.raster.MoveTo(ax, ay) }
	line := func(px, py float64) { ax, ay := at(px, py); c.raster.LineTo(ax, ay) }
	curve := func(bx, by, cx, cy, dx, dy float64) {
		ax, ay := at(bx, by)
		ex, ey := at(cx, cy)
		fx, fy := at(dx, dy)
		c.raster.CubeTo(ax, ay, ex, ey, fx, fy)
	}
	d := r * (1 - k)
	move(x+r, y)
	line(x+w-r, y)
	curve(x+w-d, y, x+w, y+d, x+w, y+r)
	line(x+w, y+h-r)
	curve(x+w, y+h-d, x+w-d, y+h, x+w-r, y+h)
	line(x+r, y+h)
	curve(x+d, y+h, x, y+h-d, x, y+h-r)
	line(x, y+r)
	curve(x, y+d, x+d, y, x+r, y)
	c.raster.ClosePath()
}

func (c *canvas) box(x, y, w, h, r float64, tint color.NRGBA) {
	if w <= 0 || h <= 0 {
		return
	}
	c.fill(x, y, x+w, y+h, tint, func(at func(x, y float64) (float32, float32)) { c.roundedPath(at, x, y, w, h, r) })
}

// frame draws the outline of a box inside its bounds.
func (c *canvas) frame(x, y, w, h, r, line float64, tint color.NRGBA) {
	path := func(px, py, pw, ph float64) {
		c.box(px, py, pw, ph, 0, tint)
	}
	if r == 0 {
		path(x, y, w, line)
		path(x, y+h-line, w, line)
		path(x, y+line, line, h-2*line)
		path(x+w-line, y+line, line, h-2*line)
		return
	}
	outer, inner := polygon(x, y, w, h, r), polygon(x+line, y+line, w-2*line, h-2*line, max(0, r-line))
	c.fill(x, y, x+w, y+h, tint, func(at func(x, y float64) (float32, float32)) {
		c.closed(at, outer)
		for low, high := 0, len(inner)-1; low < high; low, high = low+1, high-1 {
			inner[low], inner[high] = inner[high], inner[low]
		}
		c.closed(at, inner)
	})
}

func polygon(x, y, w, h, r float64) []point {
	const steps = 8
	out := make([]point, 0, 4*(steps+1))
	for corner, center := range []point{{x + w - r, y + r}, {x + w - r, y + h - r}, {x + r, y + h - r}, {x + r, y + r}} {
		for step := range steps + 1 {
			angle := (float64(corner) - 1 + float64(step)/steps) * math.Pi / 2
			out = append(out, point{center.x + r*math.Cos(angle), center.y + r*math.Sin(angle)})
		}
	}
	return out
}

func (c *canvas) closed(at func(x, y float64) (float32, float32), outline []point) {
	for index, p := range outline {
		x, y := at(p.x, p.y)
		if index == 0 {
			c.raster.MoveTo(x, y)
		} else {
			c.raster.LineTo(x, y)
		}
	}
	c.raster.ClosePath()
}

func (c *canvas) dot(x, y, r float64, tint color.NRGBA) { c.box(x-r, y-r, 2*r, 2*r, r, tint) }

func bounds(points []point) (x0, y0, x1, y1 float64) {
	x0, y0, x1, y1 = math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, p := range points {
		x0, y0, x1, y1 = min(x0, p.x), min(y0, p.y), max(x1, p.x), max(y1, p.y)
	}
	return x0, y0, x1, y1
}

// area fills the space between a line and a horizontal base.
func (c *canvas) area(points []point, base float64, tint color.NRGBA) {
	if len(points) < 2 {
		return
	}
	outline := append([]point{{points[0].x, base}}, points...)
	outline = append(outline, point{points[len(points)-1].x, base})
	x0, y0, x1, y1 := bounds(outline)
	c.fill(x0, y0, x1, y1+1, tint, func(at func(x, y float64) (float32, float32)) { c.closed(at, outline) })
}

// line strokes a polyline. Every segment is a separate quad in one path, so joints are covered once.
func (c *canvas) line(points []point, thickness float64, tint color.NRGBA) {
	if len(points) < 2 {
		return
	}
	x0, y0, x1, y1 := bounds(points)
	c.fill(x0-thickness, y0-thickness, x1+thickness, y1+thickness, tint, func(at func(x, y float64) (float32, float32)) {
		for index := 1; index < len(points); index++ {
			a, b := points[index-1], points[index]
			length := math.Hypot(b.x-a.x, b.y-a.y)
			if length == 0 {
				continue
			}
			ux, uy := (b.x-a.x)/length*thickness/2, (b.y-a.y)/length*thickness/2
			// Extend the ends a little so that joints have no gaps.
			c.closed(at, []point{{a.x - ux/2 - uy, a.y - uy/2 + ux}, {a.x - ux/2 + uy, a.y - uy/2 - ux}, {b.x + ux/2 + uy, b.y + uy/2 - ux}, {b.x + ux/2 - uy, b.y + uy/2 + ux}})
		}
	})
}
