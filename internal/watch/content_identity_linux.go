package watch

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

var linuxContentReuseSupported = sync.OnceValue(func() bool {
	var name unix.Utsname
	if err := unix.Uname(&name); err != nil {
		return false
	}
	release := make([]byte, 0, len(name.Release))
	for _, value := range name.Release {
		if value == 0 {
			break
		}
		release = append(release, byte(value))
	}
	return linuxKernelAtLeast613(string(release))
})

func linuxKernelAtLeast613(release string) bool {
	parts := strings.SplitN(release, ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	return majorErr == nil && minorErr == nil && (major > 6 || major == 6 && minor >= 13)
}

func contentReuseFilesystem(path string) bool {
	if !linuxContentReuseSupported() {
		return false
	}
	var info unix.Statfs_t
	if err := unix.Statfs(path, &info); err != nil {
		return false
	}
	// Linux 6.13 enabled multigrain ctime for these local filesystems. Once
	// ctime has been observed, their next data change is guaranteed to expose a
	// distinct value. Keep unknown, network, and layered filesystems on the
	// complete-hash path because statfs does not prove the backing inode type.
	switch int64(info.Type) {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		return true
	default:
		return false
	}
}

type contentReuseMount struct {
	path   string
	prefix string
	id     uint64
}

type contentReuseDomains struct {
	mounts []contentReuseMount
}

func newContentReuseDomains() contentReuseDomains {
	if !linuxContentReuseSupported() {
		return contentReuseDomains{}
	}
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return contentReuseDomains{}
	}
	domains := parseContentReuseDomains(file)
	if err := file.Close(); err != nil {
		return contentReuseDomains{}
	}
	return domains
}

func parseContentReuseDomains(reader io.Reader) contentReuseDomains {
	var mounts []contentReuseMount
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 5 {
			return contentReuseDomains{}
		}
		id, err := strconv.ParseUint(fields[0], 10, 64)
		path, ok := unescapeMountInfoPath(fields[4])
		if err != nil || !ok {
			return contentReuseDomains{}
		}
		path = filepath.Clean(path)
		prefix := path
		if path != string(filepath.Separator) {
			prefix += string(filepath.Separator)
		}
		mounts = append(mounts, contentReuseMount{path: path, prefix: prefix, id: id})
	}
	if scanner.Err() != nil {
		return contentReuseDomains{}
	}
	slices.SortFunc(mounts, func(left, right contentReuseMount) int {
		return cmp.Compare(len(right.path), len(left.path))
	})
	return contentReuseDomains{mounts: mounts}
}

func unescapeMountInfoPath(value string) (string, bool) {
	var result strings.Builder
	result.Grow(len(value))
	for index := 0; index < len(value); index++ {
		if value[index] != '\\' {
			result.WriteByte(value[index])
			continue
		}
		if index+3 >= len(value) {
			return "", false
		}
		escape := value[index+1 : index+4]
		switch escape {
		case "011":
			result.WriteByte('\t')
		case "012":
			result.WriteByte('\n')
		case "040":
			result.WriteByte(' ')
		case "134":
			result.WriteByte('\\')
		default:
			return "", false
		}
		index += 3
	}
	return result.String(), true
}

func (domains contentReuseDomains) lookup(path string) (uint64, bool) {
	for _, mount := range domains.mounts {
		if path == mount.path || strings.HasPrefix(path, mount.prefix) {
			return mount.id, true
		}
	}
	return 0, false
}

func contentReuseIdentity(_ string, info fs.FileInfo) ([reuseIdentitySize]byte, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return [reuseIdentitySize]byte{}, false
	}
	var data [4 * 8]byte
	binary.LittleEndian.PutUint64(data[0:8], uint64(stat.Dev))
	binary.LittleEndian.PutUint64(data[8:16], stat.Ino)
	// Preserve the signed timespec bit patterns. Linux permits timestamps before
	// the Unix epoch, and Go defines signed-to-unsigned conversion modulo 2^64.
	// #nosec G115 -- Intentional bit-preserving conversion modulo 2^64.
	binary.LittleEndian.PutUint64(data[16:24], uint64(stat.Ctim.Sec))
	// #nosec G115 -- Intentional bit-preserving conversion modulo 2^64.
	binary.LittleEndian.PutUint64(data[24:32], uint64(stat.Ctim.Nsec))
	digest := sha256.Sum256(data[:])
	return [reuseIdentitySize]byte(digest[:reuseIdentitySize]), true
}
