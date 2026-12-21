package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
)

const (
	declarationLimit = 2 << 20
	checksumLimit    = 16 << 20
)

// A configured workspace can intentionally group a nested module with
// replacements outside the module. Respect that profile only when it actually
// selects the launch module.
func workspaceUses(ctx context.Context, file, moduleRoot string) bool {
	dir, err := safefs.OpenRoot(filepath.Dir(file))
	if err != nil {
		return false
	}
	data, _, err := safefs.ReadFile(ctx, dir, filepath.Base(file), declarationLimit)
	if errors.Join(err, dir.Close()) != nil {
		return false
	}
	work, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		return false
	}
	for _, use := range work.Use {
		path := use.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(file), path)
		}
		canonical, err := project.CanonicalPath(path)
		if err == nil && canonical == moduleRoot {
			return true
		}
	}
	return false
}

type modulePins struct {
	required []module.Version
	skip     map[string]bool
	sums     map[module.Version]string
}

// Read only declarations and sums from the selected tree. Do not execute Go
// in the checkout, follow replacements, or fetch a workspace's own modules.
func readPins(ctx context.Context, root string) (_ modulePins, resultErr error) {
	var pins modulePins
	dir, err := safefs.OpenRoot(root)
	if err != nil {
		return pins, err
	}
	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()
	if _, err := dir.Lstat(filepath.Join("vendor", "modules.txt")); err == nil {
		return pins, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return pins, err
	}
	pins.skip = make(map[string]bool)
	pins.sums = make(map[module.Version]string)
	members := []string{"."}
	budget := int64(checksumLimit)
	data, _, err := safefs.ReadFile(ctx, dir, "go.work", declarationLimit)
	if err == nil {
		work, err := modfile.ParseWork("go.work", data, nil)
		if err != nil {
			return pins, errors.New("cannot parse go.work for public module preparation")
		}
		pins.skipReplaced(work.Replace)
		members = nil
		for _, use := range work.Use {
			name := use.Path
			if filepath.IsAbs(name) {
				name, err = filepath.Rel(root, name)
				if err != nil {
					return pins, err
				}
			}
			// A member outside this checkout may provide a required
			// module locally. Never guess its module path or query it.
			if !filepath.IsLocal(name) {
				return pins, errors.New("workspace has an external member")
			}
			members = append(members, filepath.Clean(name))
		}
		if len(members) > 128 {
			return pins, errors.New("too many workspace members for automatic preparation")
		}
		if err := pins.readSums(ctx, dir, "go.work.sum", &budget); err != nil {
			return pins, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return pins, err
	}
	for _, member := range members {
		data, _, err := safefs.ReadFile(ctx, dir, filepath.Join(member, "go.mod"), min(declarationLimit, budget))
		if err != nil {
			return pins, err
		}
		budget -= int64(len(data))
		mod, err := modfile.Parse("go.mod", data, nil)
		if err != nil || mod.Module == nil {
			return pins, errors.New("cannot parse go.mod for public module preparation")
		}
		pins.skip[mod.Module.Mod.Path] = true
		pins.skipReplaced(mod.Replace)
		for _, req := range mod.Require {
			pins.required = append(pins.required, req.Mod)
		}
		if err := pins.readSums(ctx, dir, filepath.Join(member, "go.sum"), &budget); err != nil {
			return pins, err
		}
	}
	return pins, nil
}

func (p modulePins) skipReplaced(replacements []*modfile.Replace) {
	for _, r := range replacements {
		p.skip[r.Old.Path] = true
	}
}

func (p modulePins) readSums(ctx context.Context, dir *os.Root, name string, budget *int64) error {
	data, _, err := safefs.ReadFile(ctx, dir, name, *budget)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	*budget -= int64(len(data))
	for line := range bytes.Lines(data) {
		fields := strings.Fields(string(line))
		if len(fields) != 3 || !strings.HasPrefix(fields[2], "h1:") {
			continue
		}
		sum, err := base64.StdEncoding.DecodeString(fields[2][3:])
		if err != nil || len(sum) != 32 {
			continue
		}
		key := module.Version{Path: fields[0], Version: fields[1]}
		if old := p.sums[key]; old != "" && old != fields[2] {
			return errors.New("conflicting module checksums")
		}
		p.sums[key] = fields[2]
	}
	return nil
}

func modKey(m module.Version) module.Version {
	m.Version += "/go.mod"
	return m
}

func (p modulePins) missing(cache, private string) ([]module.Version, error) {
	var missing []module.Version
	seen := make(map[module.Version]bool)
	for _, m := range p.required {
		if seen[m] || p.skip[m.Path] || p.sums[m] == "" || p.sums[modKey(m)] == "" {
			continue
		}
		seen[m] = true
		host, _, _ := strings.Cut(m.Path, "/")
		switch host {
		case "github.com", "golang.org", "google.golang.org", "gopkg.in", "go.opentelemetry.io",
			"go.uber.org", "charm.land", "modernc.org", "go.mongodb.org", "k8s.io", "sigs.k8s.io",
			"mvdan.cc", "honnef.co", "cloud.google.com":
		default:
			continue
		}
		if module.MatchPrefixPatterns(private, m.Path) || module.Check(m.Path, m.Version) != nil || module.CanonicalVersion(m.Version) != m.Version {
			continue
		}
		path, err := module.EscapePath(m.Path)
		if err != nil {
			return nil, err
		}
		v, err := module.EscapeVersion(m.Version)
		if err != nil {
			return nil, err
		}
		base := filepath.Join(cache, "cache", "download", path, "@v", v)
		info, err := os.Stat(filepath.Join(cache, path+"@"+v))
		if err == nil && info.IsDir() && regularFile(base+".mod") && regularFile(base+".ziphash") {
			if _, err = os.Lstat(base + ".partial"); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		missing = append(missing, m)
		if len(missing) > 128 {
			return nil, fmt.Errorf("more than 128 public modules are missing; prepare this project with Go first")
		}
	}
	return missing, nil
}

func regularFile(name string) bool {
	info, err := os.Lstat(name)
	return err == nil && info.Mode().IsRegular()
}
