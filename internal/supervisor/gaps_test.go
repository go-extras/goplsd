package supervisor

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/mod/sumdb/dirhash"

	"github.com/go-extras/goplsd/internal/contract"
)

func gapFixture(t *testing.T, files map[string]string) (root, cache string, spec SessionSpec) {
	t.Helper()
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	cache, err = filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	for name, text := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
	}
	environment := os.Environ()
	for key, value := range map[string]string{"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off",
		"GOFLAGS": "-mod=readonly", "CGO_ENABLED": "0", "GOMODCACHE": cache} {
		environment = setEnv(environment, key, value)
	}
	return root, cache, SessionSpec{Root: root, ModuleRoots: []string{root}, GoExecutable: fixtureGoExecutable(t), Environment: environment}
}

const gapModule = "module example.test/gaps\n\ngo 1.26.0\n"

func TestInspectWorkspaceNamesWhatIsMissing(t *testing.T) {
	const requires = "\nrequire (\n\texample.invalid/absent v1.2.3\n\texample.invalid/unsummed v1.0.0\n)\n"
	const sums = "example.invalid/absent v1.2.3 h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=\n" +
		"example.invalid/absent v1.2.3/go.mod h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=\n"
	for _, test := range []struct {
		name     string
		files    map[string]string
		affected []string
		problem  contract.PackageProblem
	}{
		{
			name: "module that is not downloaded",
			files: map[string]string{
				"go.mod": gapModule + requires, "go.sum": sums,
				"uses/uses.go": "package uses\n\nimport (\n\t\"fmt\"\n\n\t\"example.invalid/absent/deep\"\n)\n\nvar _ = fmt.Sprint(deep.X)\n",
				"top/top.go":   "package top\n\nimport _ \"example.test/gaps/uses\"\n",
			},
			affected: []string{"example.test/gaps/top", "example.test/gaps/uses"},
			problem: contract.PackageProblem{Package: "example.test/gaps/uses", Position: "uses/uses.go:6", Import: "example.invalid/absent/deep",
				Module: "example.invalid/absent@v1.2.3", Reason: "its module example.invalid/absent@v1.2.3 is not in the module cache",
				Repair: "go mod download example.invalid/absent@v1.2.3"},
		},
		{
			name: "import without a requirement",
			files: map[string]string{
				"uses/uses.go": "package uses\n\nimport _ \"example.invalid/unknown\"\n",
			},
			affected: []string{"example.test/gaps/uses"},
			problem: contract.PackageProblem{Package: "example.test/gaps/uses", Position: "uses/uses.go:3", Import: "example.invalid/unknown",
				Reason: "no module in go.mod provides it", Repair: "go mod tidy"},
		},
		{
			name: "module without a checksum",
			files: map[string]string{
				"go.mod":       gapModule + requires,
				"uses/uses.go": "package uses\n\nimport _ \"example.invalid/unsummed\"\n",
			},
			affected: []string{"example.test/gaps/uses"},
			problem: contract.PackageProblem{Package: "example.test/gaps/uses", Position: "uses/uses.go:3", Import: "example.invalid/unsummed",
				Module: "example.invalid/unsummed@v1.0.0", Reason: "go.sum has no entry for its module example.invalid/unsummed@v1.0.0", Repair: "go mod tidy"},
		},
		{
			name: "replaced module that is not downloaded",
			files: map[string]string{
				"go.mod": gapModule + "\nrequire example.invalid/old v1.0.0\n\nreplace example.invalid/old => example.invalid/absent v1.2.3\n", "go.sum": sums,
				"uses/uses.go": "package uses\n\nimport _ \"example.invalid/old\"\n",
			},
			affected: []string{"example.test/gaps/uses"},
			problem: contract.PackageProblem{Package: "example.test/gaps/uses", Position: "uses/uses.go:3", Import: "example.invalid/old",
				Module: "example.invalid/absent@v1.2.3", Reason: "its module example.invalid/absent@v1.2.3 is not in the module cache",
				Repair: "go mod download example.invalid/absent@v1.2.3"},
		},
		{
			name: "files of two packages in one directory",
			files: map[string]string{
				"half/half.go": "package half\n", "half/other.go": "package other\n",
			},
			affected: []string{"example.test/gaps/half"},
			problem: contract.PackageProblem{Package: "example.test/gaps/half",
				Reason: "found packages half (half.go) and other (other.go) in half"},
		},
		{
			name: "file without a package clause",
			files: map[string]string{
				"half/half.go": "func Unfinished() {}\n",
			},
			affected: []string{"example.test/gaps/half"},
			problem: contract.PackageProblem{Package: "example.test/gaps/half", Position: "half/half.go:1",
				Reason: "expected 'package', found 'func'"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			files := map[string]string{"go.mod": gapModule, "good/good.go": "package good\n"}
			maps.Copy(files, test.files)
			root, _, spec := gapFixture(t, files)
			gaps, err := InspectWorkspace(t.Context(), t.TempDir(), spec)
			c.Assert(err, qt.IsNil)
			report := gaps.Report()
			c.Assert(report, qt.IsNotNil)
			c.Check(report.Packages, qt.Equals, len(test.affected)+1)
			c.Check(report.Affected, qt.Equals, len(test.affected))
			c.Check(report.AffectedPackages, qt.DeepEquals, test.affected)
			c.Check(report.Problems, qt.DeepEquals, []contract.PackageProblem{test.problem})
			for name := range test.files {
				if filepath.Dir(name) == "uses" || filepath.Dir(name) == "half" {
					c.Check(gaps.Mentions(filepath.Join(root, filepath.FromSlash(name))), qt.IsTrue)
				}
			}
			c.Check(gaps.Mentions(filepath.Join(root, "good", "good.go")), qt.IsFalse)
			c.Check(gaps.Repaired(), qt.IsFalse)
			// The process backend has no way to tell the client.
			c.Check(DiagnoseWorkspace(t.Context(), t.TempDir(), spec), qt.IsNotNil)
		})
	}
}

func TestGapsNoticeADownload(t *testing.T) {
	c := qt.New(t)
	_, cache, spec := gapFixture(t, map[string]string{
		"go.mod": gapModule + "\nrequire example.invalid/Absent v1.2.3\n",
		"go.sum": "example.invalid/Absent v1.2.3 h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=\n" +
			"example.invalid/Absent v1.2.3/go.mod h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=\n",
		"good/good.go": "package good\n",
		"uses/uses.go": "package uses\n\nimport _ \"example.invalid/Absent\"\n",
	})
	gaps, err := InspectWorkspace(t.Context(), t.TempDir(), spec)
	c.Assert(err, qt.IsNil)
	c.Assert(gaps.Repaired(), qt.IsFalse)
	c.Assert(os.MkdirAll(filepath.Join(cache, "example.invalid", "!absent@v1.2.3"), 0o700), qt.IsNil)
	c.Assert(gaps.Repaired(), qt.IsTrue)
}

func TestGapsOfSeveralModules(t *testing.T) {
	const dependency = "module example.invalid/absent\n\ngo 1.26.0\n"
	sum, err := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(dependency)), nil })
	qt.New(t).Assert(err, qt.IsNil)
	var sums string
	for _, version := range []string{"v1.1.0", "v1.2.0"} {
		sums += "example.invalid/absent " + version + " h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=\nexample.invalid/absent " + version + "/go.mod " + sum + "\n"
	}
	const uses = "package uses\n\nimport _ \"example.invalid/absent\"\n"
	files := map[string]string{
		"go.work":    "go 1.26.0\n\nuse (\n\t./one\n\t./two\n)\n",
		"one/go.mod": "module example.test/one\n\ngo 1.26.0\n\nrequire example.invalid/absent v1.2.0\n", "one/go.sum": sums,
		"one/good/good.go": "package good\n", "one/uses/uses.go": uses,
		"two/go.mod": "module example.test/two\n\ngo 1.26.0\n\nrequire example.invalid/absent v1.1.0\n", "two/go.sum": sums, "two/uses/uses.go": uses,
	}
	for _, test := range []struct {
		name    string
		work    bool
		modules []string
		absent  string
	}{
		// The Go command selects the highest version for all modules.
		{name: "workspace", work: true, modules: []string{"example.invalid/absent@v1.2.0", "example.invalid/absent@v1.2.0"}, absent: "absent@v1.2.0"},
		{name: "separate modules", modules: []string{"example.invalid/absent@v1.2.0", "example.invalid/absent@v1.1.0"}, absent: "absent@v1.1.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root, cache, spec := gapFixture(t, files)
			// The Go command has the go.mod files of the versions, not their code.
			downloads := filepath.Join(cache, "cache", "download", "example.invalid", "absent", "@v")
			c.Assert(os.MkdirAll(downloads, 0o700), qt.IsNil)
			for _, version := range []string{"v1.1.0", "v1.2.0"} {
				c.Assert(os.WriteFile(filepath.Join(downloads, version+".mod"), []byte(dependency), 0o600), qt.IsNil)
			}
			one, two := filepath.Join(root, "one"), filepath.Join(root, "two")
			spec.ModuleRoots = []string{one, two}
			if test.work {
				spec.Environment = setEnv(spec.Environment, "GOWORK", filepath.Join(root, "go.work"))
			}
			gaps, err := InspectWorkspace(t.Context(), "", spec)
			c.Assert(err, qt.IsNil)
			// The same place in two modules is two problems.
			c.Assert(gaps.Report().Problems, qt.HasLen, 2)
			for i, problem := range gaps.Report().Problems {
				c.Check(problem.Position, qt.Equals, "uses/uses.go:3")
				c.Check(problem.Module, qt.Equals, test.modules[i])
			}
			c.Check(gaps.Mentions(filepath.Join(one, "uses", "uses.go")), qt.IsTrue)
			c.Check(gaps.Mentions(filepath.Join(two, "uses", "uses.go")), qt.IsTrue)
			c.Assert(gaps.Repaired(), qt.IsFalse)
			c.Assert(os.MkdirAll(filepath.Join(cache, "example.invalid", test.absent), 0o700), qt.IsNil)
			c.Assert(gaps.Repaired(), qt.IsTrue)
		})
	}
}

func TestInspectWorkspaceRefusesAProjectWithoutACompletePackage(t *testing.T) {
	c := qt.New(t)
	_, _, spec := gapFixture(t, map[string]string{
		"go.mod": gapModule, "a.go": "package gaps\n\nimport _ \"example.invalid/unknown\"\n", "top/top.go": "package top\n\nimport _ \"example.test/gaps\"\n",
	})
	gaps, err := InspectWorkspace(t.Context(), t.TempDir(), spec)
	c.Assert(err, qt.ErrorMatches, ".*module inputs.*")
	c.Assert(gaps.Report().Affected, qt.Equals, 2)
	c.Assert(gaps.Report().Problems[0].Import, qt.Equals, "example.invalid/unknown")
}

func TestSplitPosition(t *testing.T) {
	for _, test := range []struct {
		position, file string
		line           int
	}{
		{"a/b.go:7:2", "a/b.go", 7}, {"b.go:7", "b.go", 7}, {`C:\x\b.go:7:2`, `C:\x\b.go`, 7}, {"", "", 0}, {"b.go", "", 0},
	} {
		c := qt.New(t)
		file, line, ok := splitPosition(test.position)
		c.Check(file, qt.Equals, test.file)
		c.Check(line, qt.Equals, test.line)
		c.Check(ok, qt.Equals, test.file != "")
	}
}
