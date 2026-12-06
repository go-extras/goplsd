package semanticindex

import (
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestFilteredGraphUsesRemappedTestDependency(t *testing.T) {
	c := qt.New(t)
	const plain = "example.test/helper"
	const mapped = plain + " [example.test/app.test]"
	order, err := filterWorkspacePackages([]packageInput{
		{ImportPath: mapped, DepOnly: true},
		{ImportPath: "example.test/app", Imports: []string{plain}, ImportMap: map[string]string{plain: mapped}},
	}, Workspace{}, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(order, qt.HasLen, 2)
	c.Assert(order[0].ImportPath, qt.Equals, mapped)
	builder := keyBuilder{ctx: t.Context(), stats: &Work{StageNanos: make(map[string]int64)}}
	_, err = builder.version(order[1], map[string]string{mapped: "selected artifact"})
	c.Assert(err, qt.IsNil)
}
