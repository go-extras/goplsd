package watch

import (
	"context"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// A non-recursive membership pass only needs a readable directory stream.
// A checked relative open and descriptor identity bind it to the path Lstat
// supplied by the caller. Root.OpenFile keeps the operation inside its root.
func (c *reuseParentCache) validateDirectDirectoryNames(ctx context.Context, parent *os.Root, name string, before fs.FileInfo, entry Fingerprint, index int) (fs.FileInfo, bool) {
	stream, err := parent.OpenFile(name, unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, false
	}
	info, err := stream.Stat()
	valid := err == nil && os.SameFile(before, info) && c.directDirectoryIdentity(ctx, info, entry, index)
	if valid {
		valid = matchDirectoryNames(c.manifest, index, func(visit func(string) error) error {
			return readDirectoryStream(stream, visit)
		})
	}
	if stream.Close() != nil || !valid {
		return nil, false
	}
	after, err := parent.Lstat(name)
	return after, err == nil && after.Mode() == entry.Mode && os.SameFile(before, after)
}

func (c *reuseParentCache) directDirectoryIdentity(ctx context.Context, info fs.FileInfo, entry Fingerprint, index int) bool {
	if !validateReuseDirectoryIdentity(ctx, nil, info, entry) {
		return false
	}
	if entry.ReuseIdentity == ([reuseIdentitySize]byte{}) {
		return true
	}
	identity, ok := c.contentReuseIdentity(c.manifest.nodes[index].path, info)
	return ok && identity == entry.ReuseIdentity
}
