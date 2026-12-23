// Package access finds directories that do not let goplsd in.
//
// macOS decides for every program whether it may read a removable or network
// volume. Until the user answers, the program waits in open, and so does each
// Go command that the service starts. Nothing fails, so a load only looks slow.
package access

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"
	"syscall"
	"time"
)

// Reason says why a directory cannot be read.
type Reason int

const (
	// Waiting means that the operating system has not answered.
	Waiting Reason = iota + 1
	// Refused means that a policy of the operating system forbids the access.
	Refused
	// Forbidden means that the mode of the directory forbids it.
	Forbidden
)

// Blocked is a directory that cannot be read.
type Blocked struct {
	Path   string
	Reason Reason
}

// Prober reads directories. An attempt that does not return cannot be
// canceled, so there is at most one for each directory.
type Prober struct {
	mu      sync.Mutex
	running map[string]*attempt
}

type attempt struct {
	directory string
	started   time.Time
	done      chan struct{}
	err       error
}

// Check returns the first directory that cannot be read, or nil. Each has the
// limit to answer, counted from the start of its attempt, so only the first
// call waits for a blocked one. A missing directory is not blocked.
func (p *Prober) Check(ctx context.Context, limit time.Duration, directories ...string) *Blocked {
	attempts := make([]*attempt, 0, len(directories))
	for _, directory := range directories {
		attempts = append(attempts, p.start(directory))
	}
	for _, a := range attempts {
		if !a.wait(ctx, limit) {
			if ctx.Err() != nil {
				return nil
			}
			return &Blocked{Path: a.directory, Reason: Waiting}
		}
		switch {
		case errors.Is(a.err, syscall.EPERM):
			return &Blocked{Path: a.directory, Reason: Refused}
		case errors.Is(a.err, fs.ErrPermission):
			return &Blocked{Path: a.directory, Reason: Forbidden}
		}
	}
	return nil
}

func (a *attempt) wait(ctx context.Context, limit time.Duration) bool {
	select {
	case <-a.done: // Even if the limit is over.
		return true
	default:
	}
	timer := time.NewTimer(time.Until(a.started.Add(limit)))
	defer timer.Stop()
	select {
	case <-a.done:
		return true
	case <-timer.C:
	case <-ctx.Done():
	}
	return false
}

func (p *Prober) start(directory string) *attempt {
	p.mu.Lock()
	defer p.mu.Unlock()
	if running := p.running[directory]; running != nil {
		return running
	}
	a := &attempt{directory: directory, started: time.Now(), done: make(chan struct{})}
	if p.running == nil {
		p.running = make(map[string]*attempt)
	}
	p.running[directory] = a
	go func() {
		a.err = read(directory)
		p.mu.Lock()
		delete(p.running, directory)
		p.mu.Unlock()
		close(a.done)
	}()
	return a
}

func read(directory string) error {
	f, err := os.Open(directory) // #nosec G304 -- Only reads one name of a directory that the user has configured.
	if err != nil {
		return err
	}
	_, err = f.Readdirnames(1)
	if closeErr := f.Close(); err == nil || errors.Is(err, io.EOF) {
		err = closeErr
	}
	return err
}
