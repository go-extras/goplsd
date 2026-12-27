package watch

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-extras/goplsd/internal/contract"
)

type pattern struct {
	expression *regexp.Regexp
	kind       int
	base       string
	relative   bool
}
type registration struct {
	patterns []pattern
	baseline Snapshot
	token    uint64
	ready    bool
}

// Set is scoped to one keeper generation. Polling uses no retained OS watch
// descriptors, and one bounded inventory can serve all its logical patterns.
type Set struct {
	mu                 sync.Mutex
	pollMu             sync.Mutex
	options            Options
	inventory          *Snapshot // from before the keeper opens
	startup            *Snapshot // the same if it is also a scan plan
	registrations      map[string]registration
	closed             bool
	degraded           bool
	registrationFailed bool
	nextToken          uint64
	observe            func(context.Context) (Snapshot, error)
}

func New(options Options) (*Set, error) {
	options, err := Pin(options)
	if err != nil {
		return nil, err
	}
	return &Set{options: cloneOptions(options), registrations: make(map[string]registration)}, nil
}

// SeedStartup lends the first registration a scan plan while the keeper
// opens. Register still checks the filesystem before acknowledging. Call
// the returned function when Open returns, even if nothing registered.
func (s *Set) SeedStartup(snapshot Snapshot) func() {
	reusable := s.options.CanReuseFullSnapshot(snapshot)
	s.mu.Lock()
	s.inventory = &snapshot
	if reusable {
		s.startup = &snapshot
	}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.inventory, s.startup = nil, nil
		s.mu.Unlock()
	}
}

// Startup returns the inventory of SeedStartup and its scope while the keeper
// opens.
func (s *Set) Startup() (Options, Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inventory == nil {
		return Options{}, Snapshot{}, false
	}
	return s.options, *s.inventory, true
}

// ObserveWith lets the owner's observation of the pinned scope give the
// baselines of new registrations. Call it before the first registration.
func (s *Set) ObserveWith(observe func(context.Context) (Snapshot, error)) { s.observe = observe }

// CanReuseFullSnapshot checks that the plan covers the same pinned scope
// and full contents. Header-only revisions can hide changes reported by Diff.
func (o Options) CanReuseFullSnapshot(snapshot Snapshot) bool {
	return snapshot.Revision != "" && snapshot.reuseTree != nil && snapshot.reuseTree.headersReady &&
		o.goHeaders == nil && o.SamePinnedScope(snapshot.reuseTree.scope)
}

// Register captures a baseline before acknowledgement. Every later poll is
// compared to this baseline, including changes racing with acknowledgement.
func (s *Set) Register(id string, raw json.RawMessage) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.RegisterContext(ctx, id, raw)
}

func (s *Set) RegisterContext(ctx context.Context, id string, raw json.RawMessage) (resultErr error) {
	defer func() {
		if resultErr != nil {
			s.mu.Lock()
			s.registrationFailed = true
			s.mu.Unlock()
		}
	}()
	if id == "" || len(id) > 256 || len(raw) > 1<<20 {
		return failure(contract.CodeInvalidConfiguration, nil)
	}
	var options struct {
		Watchers []struct {
			GlobPattern json.RawMessage `json:"globPattern"`
			Kind        *int            `json:"kind"`
		} `json:"watchers"`
	}
	if err := json.Unmarshal(raw, &options); err != nil {
		return failure(contract.CodeInvalidConfiguration, err)
	}
	if len(options.Watchers) == 0 || len(options.Watchers) > 256 {
		return failure(contract.CodeResourceExhausted, nil)
	}
	patterns := make([]pattern, 0, len(options.Watchers))
	for _, watcher := range options.Watchers {
		kind := 7
		if watcher.Kind != nil {
			kind = *watcher.Kind
		}
		if kind < 1 || kind > 7 {
			return failure(contract.CodeInvalidConfiguration, nil)
		}
		var glob, base string
		if err := json.Unmarshal(watcher.GlobPattern, &glob); err != nil {
			var relative struct {
				BaseURI json.RawMessage `json:"baseUri"`
				Pattern string          `json:"pattern"`
			}
			if err := json.Unmarshal(watcher.GlobPattern, &relative); err != nil {
				return failure(contract.CodeInvalidConfiguration, err)
			}
			var uri string
			if err := json.Unmarshal(relative.BaseURI, &uri); err != nil {
				var folder struct {
					URI string `json:"uri"`
				}
				if err := json.Unmarshal(relative.BaseURI, &folder); err != nil {
					return failure(contract.CodeInvalidConfiguration, err)
				}
				uri = folder.URI
			}
			var err error
			base, err = URIPath(uri)
			if err != nil {
				return err
			}
			allowed := false
			for _, root := range s.options.Roots {
				if Within(root, base) {
					allowed = true
				}
			}
			for _, file := range s.options.Files {
				if filepath.Clean(base) == filepath.Clean(file) || (!strings.ContainsAny(relative.Pattern, "*?[{") && filepath.Clean(filepath.Join(base, relative.Pattern)) == filepath.Clean(file)) {
					allowed = true
				}
			}
			if !allowed {
				// gopls may still request this subscription when GOWORK=off.
				// An inactive ancestor declaration cannot affect this view.
				if s.options.IgnoreAncestorGoWork && relative.Pattern == "go.work" &&
					s.options.FilterRoot != "" && Within(base, s.options.FilterRoot) && !Within(s.options.FilterRoot, base) {
					continue
				}
				return failure(contract.CodePermissionDenied, nil)
			}
			glob = relative.Pattern
		}
		expression, err := compileGlob(glob)
		if err != nil {
			return failure(contract.CodeInvalidConfiguration, err)
		}
		patterns = append(patterns, pattern{expression: expression, kind: kind, base: base, relative: !filepath.IsAbs(glob)})
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return failure(contract.CodeStaleGeneration, nil)
	}
	if _, exists := s.registrations[id]; exists {
		s.mu.Unlock()
		return failure(contract.CodeInvalidConfiguration, nil)
	}
	if len(s.registrations) >= s.options.MaxRegistrations {
		s.degraded = true
		s.mu.Unlock()
		return failure(contract.CodeResourceExhausted, nil)
	}
	s.nextToken++
	token := s.nextToken
	seed := newestBaseline(s.registrations)
	if s.startup != nil {
		seed = *s.startup
		s.startup = nil
	}
	s.registrations[id] = registration{token: token}
	s.mu.Unlock()
	var baseline Snapshot
	var err error
	if s.observe != nil {
		baseline, err = s.observe(ctx)
	} else {
		baseline, err = ScanReuse(ctx, s.options, seed)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, exists := s.registrations[id]
	if s.closed || !exists || current.token != token {
		return failure(contract.CodeStaleGeneration, nil)
	}
	if err != nil {
		s.degraded = true
		delete(s.registrations, id)
		return err
	}
	// Registrations made against the same revision share the immutable map.
	for _, other := range s.registrations {
		if other.ready && other.baseline.Revision == baseline.Revision {
			baseline = other.baseline
			break
		}
	}
	s.registrations[id] = registration{patterns: patterns, baseline: baseline, token: token, ready: true}
	return nil
}

func (s *Set) Unregister(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return failure(contract.CodeStaleGeneration, nil)
	}
	if _, exists := s.registrations[id]; !exists {
		return failure(contract.CodeInvalidConfiguration, nil)
	}
	delete(s.registrations, id)
	return nil
}

// PollSnapshot delivers changes from a complete snapshot of the set's pinned
// scope. The caller owns the freshness proof; the set still advances each
// registration only after all matching notifications are delivered. After a
// failure the next call delivers the same changes again.
func (s *Set) PollSnapshot(ctx context.Context, snapshot Snapshot, notify func(context.Context, []Event) error) error {
	return s.poll(ctx, func(context.Context) (Snapshot, error) { return snapshot, nil }, notify)
}

// PollObserved uses the owner's complete observation of the pinned scope
// for both watch delivery and a periodic freshness check. Capture the
// registrations first so a new registration never receives older events.
// If delivery called into the backend, check again after it returns. That
// later scan must not advance the baselines past any undelivered changes.
func (s *Set) PollObserved(ctx context.Context, observe func(context.Context) (Snapshot, error), notify func(context.Context, []Event) error) (Snapshot, error) {
	var snapshot Snapshot
	delivered := false
	err := s.poll(ctx, func(ctx context.Context) (Snapshot, error) {
		var err error
		snapshot, err = observe(ctx)
		return snapshot, err
	}, func(ctx context.Context, events []Event) error {
		delivered = true
		return notify(ctx, events)
	})
	if err != nil {
		return Snapshot{}, err
	}
	if delivered {
		return observe(ctx)
	}
	return snapshot, nil
}

func (s *Set) poll(ctx context.Context, observe func(context.Context) (Snapshot, error), notify func(context.Context, []Event) error) error {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return failure(contract.CodeStaleGeneration, nil)
	}
	registrations := make(map[string]registration, len(s.registrations))
	for id, registration := range s.registrations {
		if registration.ready {
			registrations[id] = registration
		}
	}
	s.mu.Unlock()
	now, err := observe(ctx)
	if err != nil {
		return err // Nothing is lost: the baselines are the same as before.
	}
	if len(registrations) == 0 {
		return nil
	}
	unique := make(map[Event]struct{})
	for _, registration := range registrations {
		for _, event := range Diff(registration.baseline, now) {
			path, err := URIPath(event.URI)
			if err != nil {
				return err
			}
			for _, pattern := range registration.patterns {
				bit := 1 << (event.Type - 1)
				if pattern.kind&bit != 0 && s.matches(pattern, path) {
					unique[event] = struct{}{}
					break
				}
			}
		}
	}
	events := make([]Event, 0, len(unique))
	for event := range unique {
		events = append(events, event)
	}
	slices.SortFunc(events, func(a, b Event) int { return strings.Compare(a.URI, b.URI) })
	if len(events) > 0 {
		if err := notify(ctx, events); err != nil {
			if ctx.Err() == nil {
				s.markDegraded() // The backend refuses the events.
			}
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return failure(contract.CodeStaleGeneration, nil)
	}
	for id, old := range registrations {
		if current, exists := s.registrations[id]; exists && current.token == old.token {
			current.baseline = now
			s.registrations[id] = current
		}
	}
	s.degraded = false
	return nil
}

// Unrelated reports whether two snapshots of the pinned scope differ only in
// regular files that no registration selects and that do not decide which
// packages the Go command finds. It does not know the files that go:embed
// selects, see EmbeddedInputChanged.
func (s *Set) Unrelated(before, after Snapshot) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	unrelated := func(path string, entry Fingerprint) bool {
		if !entry.Mode.IsRegular() || GoInputName(filepath.Base(path)) {
			return false
		}
		for _, registration := range s.registrations {
			if slices.ContainsFunc(registration.patterns, func(pattern pattern) bool { return s.matches(pattern, path) }) {
				return false
			}
		}
		return true
	}
	for path, now := range after.Entries {
		old, exists := before.Entries[path]
		if exists && old.SameObservation(now) {
			continue
		}
		if !unrelated(path, now) || exists && !unrelated(path, old) {
			return false
		}
	}
	for path, old := range before.Entries {
		if _, exists := after.Entries[path]; !exists && !unrelated(path, old) {
			return false
		}
	}
	return true
}

func (s *Set) matches(pattern pattern, path string) bool {
	if pattern.base == "" && pattern.expression.MatchString(filepath.ToSlash(path)) {
		return true
	}
	if pattern.base == "" && !pattern.relative {
		return pattern.expression.MatchString(filepath.ToSlash(path))
	}
	roots := s.options.Roots
	if pattern.base != "" {
		roots = []string{pattern.base}
	}
	for _, root := range roots {
		if !Within(root, path) {
			continue
		}
		relative, err := filepath.Rel(root, path)
		if err == nil && pattern.expression.MatchString(filepath.ToSlash(relative)) {
			return true
		}
	}
	return false
}

func (s *Set) Status() (registrations, physical int, degraded bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.registrations), 0, s.degraded || s.registrationFailed
}
func (s *Set) markDegraded() { s.mu.Lock(); defer s.mu.Unlock(); s.degraded = true }
func (s *Set) Close()        { s.mu.Lock(); defer s.mu.Unlock(); s.closed = true; clear(s.registrations) }

// newestBaseline returns the baseline of the most recently started ready
// registration. When callbacks overlap it need not be the latest scan to
// finish, but every baseline is a complete observation of the same scope and
// so a valid reuse seed. Polls and registrations scan from it with the reuse
// rules of the manager's freshness scan: an unchanged scope is proven from
// metadata and only changed files are read. Events are still diffed against
// each registration's own baseline.
func newestBaseline(registrations map[string]registration) Snapshot {
	var newest registration
	for _, registration := range registrations {
		if registration.ready && registration.token > newest.token {
			newest = registration
		}
	}
	return newest.baseline
}

// LSP glob operators: *, **, ?, character classes and brace alternatives.
// Numeric ranges are rejected explicitly rather than silently under-watched.
var numericGlobRange = regexp.MustCompile(`^\{[-+]?[0-9]+\.\.[-+]?[0-9]+\}`)

func compileGlob(glob string) (*regexp.Regexp, error) {
	if glob == "" || len(glob) > 4096 {
		return nil, errors.New("invalid glob length")
	}
	var b strings.Builder
	b.WriteString("^")
	brace := false
	for i := 0; i < len(glob); i++ {
		switch glob[i] {
		case '*':
			if i+1 < len(glob) && glob[i+1] == '*' {
				i++
				if i+1 < len(glob) && glob[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '{':
			if numericGlobRange.MatchString(glob[i:]) {
				return nil, errors.New("unsupported glob range")
			}
			if brace {
				return nil, errors.New("nested glob braces")
			}
			brace = true
			b.WriteString("(?:")
		case '}':
			if !brace {
				return nil, errors.New("unbalanced glob braces")
			}
			brace = false
			b.WriteString(")")
		case ',':
			if brace {
				b.WriteString("|")
			} else {
				b.WriteString(",")
			}
		case '[':
			end := strings.IndexByte(glob[i+1:], ']')
			if end < 0 {
				return nil, errors.New("unbalanced glob class")
			}
			end += i + 1
			class := glob[i+1 : end]
			if class == "" {
				return nil, errors.New("empty glob class")
			}
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + class + "]")
			i = end
		default:
			r, size := utf8.DecodeRuneInString(glob[i:])
			if r == utf8.RuneError && size == 1 {
				return nil, errors.New("invalid UTF-8 glob")
			}
			b.WriteString(regexp.QuoteMeta(glob[i : i+size]))
			i += size - 1
		}
	}
	parentComponent := slices.Contains(strings.Split(filepath.ToSlash(glob), "/"), "..")
	if brace || parentComponent {
		return nil, errors.New("unsupported glob range or traversal")
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
