package cli

import (
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestEngineMode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                      string
		flags                     []string
		embedded, shared          bool
		contexts, initializations int
	}{
		{name: "default", embedded: true, shared: true, contexts: 24, initializations: 6},
		{name: "explicit engine", flags: []string{"--engine"}, embedded: true, shared: true, contexts: 24, initializations: 6},
		{name: "isolated", flags: []string{"--share-packages=false"}, embedded: true, contexts: 8, initializations: 2},
		{name: "explicit native", flags: []string{"--backend=gopls", "--backend-manifest=m"}, contexts: 8, initializations: 2},
		{name: "small cap", flags: []string{"--max-contexts=2"}, embedded: true, shared: true, contexts: 2, initializations: 2},
		{name: "explicit old caps", flags: []string{"--max-contexts=8", "--max-initializing=2"}, embedded: true, shared: true, contexts: 8, initializations: 2},
		{name: "explicit initialization", flags: []string{"--max-initializing=1"}, embedded: true, shared: true, contexts: 24, initializations: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			opt, err := parse("serve", tc.flags)
			c.Assert(err, qt.IsNil)
			c.Assert(opt.embedded, qt.Equals, tc.embedded)
			c.Assert(opt.sharePackages, qt.Equals, tc.shared)
			c.Assert(opt.maxContexts, qt.Equals, tc.contexts)
			c.Assert(opt.maxInitializing, qt.Equals, tc.initializations)
		})
	}
}

func TestResilientSelection(t *testing.T) {
	c := qt.New(t)
	opt, err := parse("mcp", []string{"--multi", "--resilient", "--root", "here"})
	c.Assert(err, qt.IsNil)
	c.Assert(opt.resilient, qt.IsTrue)
	_, err = parse("mcp", []string{"--resilient"})
	c.Assert(err, qt.ErrorMatches, "--resilient requires --multi")
	_, err = parse("lsp", []string{"--resilient", "--root", "here"})
	c.Assert(err, qt.IsNotNil)
}

func TestInitializationTimeout(t *testing.T) {
	c := qt.New(t)
	defaults, err := parse("serve", nil)
	c.Assert(err, qt.IsNil)
	c.Assert(defaults.initializationTimeout, qt.Equals, 2*time.Minute)
	c.Assert(defaults.requestTimeout, qt.Equals, 30*time.Second)
	for _, args := range [][]string{{"--engine"}, {"--backend", "private-gopls", "--backend-manifest", "gopls.manifest.json"}} {
		options, err := parse("serve", append(args, "--initialization-timeout", "6m"))
		c.Assert(err, qt.IsNil)
		c.Assert(options.initializationTimeout, qt.Equals, 6*time.Minute)
		c.Assert(options.requestTimeout, qt.Equals, defaults.requestTimeout)
	}
}
