// Command render draws the worktree demo from the data of scripts/demo_report.py.
//
// A frame depends only on the film data and its time, so two renders of one film are equal.
package main

import (
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "render:", err)
		os.Exit(1)
	}
}

func run() error {
	path := flag.String("film", "", "film data written by demo_report.py")
	output := flag.String("output", "", "MP4 file to write")
	still := flag.String("still", "", "PNG file for the single frame at --from")
	speed := flag.Float64("speed", 1, "speed of the replay, the same for both sides")
	from := flag.Float64("from", 0, "first second of the video")
	to := flag.Float64("to", 0, "last second of the video, or 0 for its end")
	rate := flag.Int("fps", 60, "frames per second")
	ffmpeg := flag.String("ffmpeg", "ffmpeg", "ffmpeg executable")
	workers := flag.Int("workers", runtime.GOMAXPROCS(0), "frames drawn at the same time")
	flag.Parse()
	if *path == "" || flag.NArg() != 0 || *speed <= 0 || *rate < 1 || *workers < 1 {
		return errors.New("--film is required; --speed, --fps and --workers must be positive")
	}
	f, err := load(*path)
	if err != nil {
		return err
	}
	s := &scene{film: f, speed: *speed}
	if *still != "" {
		return writeStill(s, *still, *from)
	}
	last := s.seconds()
	if *to > 0 {
		last = min(last, *to)
	}
	first, count := int(*from*float64(*rate)), int(last*float64(*rate))
	if count <= first {
		return errors.New("the selected range is empty")
	}
	sum := sha256.New()
	target := io.Writer(sum)
	var encoder *exec.Cmd
	var pipe io.WriteCloser
	if *output != "" {
		encoder = exec.Command(*ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "rawvideo", "-pix_fmt", "rgba",
			"-s", fmt.Sprintf("%dx%d", screenWidth, screenHeight), "-r", strconv.Itoa(*rate), "-i", "-",
			"-vf", "scale=out_color_matrix=bt709:out_range=tv", "-c:v", "libx264", "-preset", "slow", "-crf", "17", "-pix_fmt", "yuv420p",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-threads", "8",
			"-map_metadata", "-1", "-fflags", "+bitexact", "-flags:v", "+bitexact", "-movflags", "+faststart", *output)
		encoder.Stderr = os.Stderr
		if pipe, err = encoder.StdinPipe(); err != nil {
			return fmt.Errorf("open the encoder: %w", err)
		}
		if err := encoder.Start(); err != nil {
			return fmt.Errorf("start the encoder: %w", err)
		}
		target = io.MultiWriter(sum, pipe)
	}
	err = frames(s, target, first, count, *rate, *workers)
	if encoder != nil {
		err = errors.Join(err, pipe.Close(), encoder.Wait())
	}
	if err != nil {
		return err
	}
	fmt.Printf("frames %d seconds %.2f sha256 %x\n", count-first, float64(count-first)/float64(*rate), sum.Sum(nil))
	return nil
}

func writeStill(s *scene, path string, at float64) error {
	c, err := newCanvas(screenWidth, screenHeight)
	if err != nil {
		return err
	}
	s.draw(c, at)
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create still: %w", err)
	}
	return errors.Join(png.Encode(file, c.pixels), file.Close())
}

// frames draws in parallel and writes in order.
func frames(s *scene, target io.Writer, first, end, rate, workers int) error {
	type slot struct {
		canvas *canvas
		done   chan struct{}
	}
	slots := make([]slot, workers)
	for index := range slots {
		c, err := newCanvas(screenWidth, screenHeight)
		if err != nil {
			return err
		}
		slots[index] = slot{canvas: c, done: make(chan struct{}, 1)}
	}
	for begin := first; begin < end; begin += workers {
		batch := min(workers, end-begin)
		for index := range batch {
			go func() {
				s.draw(slots[index].canvas, float64(begin+index)/float64(rate))
				slots[index].done <- struct{}{}
			}()
		}
		for index := range batch {
			<-slots[index].done
		}
		for index := range batch {
			if _, err := target.Write(slots[index].canvas.pixels.Pix); err != nil {
				return fmt.Errorf("write frame %d: %w", begin+index, err)
			}
		}
	}
	return nil
}
