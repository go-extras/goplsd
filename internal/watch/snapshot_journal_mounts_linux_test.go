package watch

import (
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

// A container start, an image build or a network namespace changes the
// mount table without changing what a watched path names. Only mounts on a
// root, above it or below it may invalidate a journal.
func TestRelevantMountsIgnoreUnrelatedMountPoints(t *testing.T) {
	roots := []string{"/home/dev/go/pkg/mod", "/home/dev/src/project", "/opt/go/src"}
	table := strings.Join([]string{
		"22 1 252:0 / / rw,relatime shared:1 - ext4 /dev/root rw",
		"23 22 0:21 / /run rw,nosuid shared:5 - tmpfs tmpfs rw",
		"24 23 0:4 net:[4026532] /run/docker/netns/d0850ea8ded9 rw shared:6 - nsfs nsfs rw",
		"25 22 0:50 / /var/lib/docker/rootfs/overlayfs/4bf435 rw,relatime - overlay overlay rw,lowerdir=/a",
		"26 22 0:51 / /home rw,relatime shared:7 - ext4 /dev/home rw",
		"27 26 0:52 / /home/dev/src/project/vendor rw - tmpfs tmpfs rw",
		"28 22 0:53 / /home/dev/src/project\\040copy rw - tmpfs tmpfs rw",
		"29 22 0:54 / /opt/go rw - squashfs /dev/loop0 ro",
		"30 22 0:55 / /home/dev/src/project-old rw - tmpfs tmpfs rw",
		"",
	}, "\n")
	got := selectRelevantMounts(table, roots)
	c := qt.New(t)
	c.Assert(got, qt.DeepEquals, []string{
		"22 1 252:0 / / rw,relatime shared:1 - ext4 /dev/root rw",
		"26 22 0:51 / /home rw,relatime shared:7 - ext4 /dev/home rw",
		"27 26 0:52 / /home/dev/src/project/vendor rw - tmpfs tmpfs rw",
		"29 22 0:54 / /opt/go rw - squashfs /dev/loop0 ro",
	})
}

// The kernel escapes only space, tab, newline and backslash in mountinfo
// paths, so other Unicode spaces arrive as they are and must not split a field.
func TestRelevantMountsKeepUnicodeSpacesInMountPoints(t *testing.T) {
	roots := []string{"/srv/a\u00a0b"}
	for _, tc := range []struct {
		name string
		line string
		want bool
	}{
		{name: "below a root with a no-break space", line: "31 22 0:56 / /srv/a\u00a0b/nested rw - tmpfs tmpfs rw", want: true},
		{name: "beside a root with a no-break space", line: "32 22 0:57 / /srv/a\u00a0c rw - tmpfs tmpfs rw", want: false},
		{name: "escaped ASCII space", line: "33 22 0:58 / /srv/a\\040b rw - tmpfs tmpfs rw", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := selectRelevantMounts(tc.line+"\n", roots)
			qt.New(t).Assert(len(got) == 1, qt.Equals, tc.want)
		})
	}
}

func TestMountAffectsRootsAncestorsAndDescendants(t *testing.T) {
	roots := []string{"/srv/a", "/srv/b/c"}
	bound := map[string]bool{"/srv/a": true, "/srv/b/c": true}
	for _, tc := range []struct {
		point string
		want  bool
	}{
		{point: "/", want: true},
		{point: "/srv", want: true},
		{point: "/srv/a", want: true},
		{point: "/srv/a/deep/mount", want: true},
		{point: "/srv/b", want: true},
		{point: "/srv/b/c/d", want: true},
		{point: "/srv/b/other", want: false},
		{point: "/srv/ab", want: false},
		{point: "/srv/a-old", want: false},
		{point: "/var/lib/docker/overlay2/x/merged", want: false},
	} {
		t.Run(tc.point, func(t *testing.T) {
			qt.New(t).Assert(mountAffects(tc.point, roots, bound), qt.Equals, tc.want)
		})
	}
}

func TestUnescapeMountPathDecodesOctalEscapes(t *testing.T) {
	for _, tc := range []struct {
		field string
		want  string
	}{
		{field: "/plain", want: "/plain"},
		{field: "/with\\040space", want: "/with space"},
		{field: "/tab\\011and\\012newline", want: "/tab\tand\nnewline"},
		{field: "/back\\134slash", want: "/back\\slash"},
		{field: "/short\\04", want: "/short\\04"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			qt.New(t).Assert(unescapeMountPath(tc.field), qt.Equals, tc.want)
		})
	}
}
