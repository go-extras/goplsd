#include <assert.h>
#include <fcntl.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/attr.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

static uint32_t word(const unsigned char *p) {
    uint32_t value;
    memcpy(&value, p, sizeof(value));
    return value;
}

static uint64_t wide(const unsigned char *p) {
    uint64_t value;
    memcpy(&value, p, sizeof(value));
    return value;
}

static uint32_t scan(int directory, const struct stat *info) {
    struct attrlist attrs = {
        .bitmapcount = ATTR_BIT_MAP_COUNT,
        .commonattr = ATTR_CMN_RETURNED_ATTRS | ATTR_CMN_NAME | ATTR_CMN_ERROR |
            ATTR_CMN_DEVID | ATTR_CMN_OBJTYPE | ATTR_CMN_CRTIME | ATTR_CMN_MODTIME |
            ATTR_CMN_ACCESSMASK | ATTR_CMN_FLAGS | ATTR_CMN_GEN_COUNT | ATTR_CMN_FILEID,
        .fileattr = ATTR_FILE_DATALENGTH,
    };
    _Alignas(8) unsigned char page[4096];
    int stream = openat(directory, ".", O_RDONLY | O_DIRECTORY);
    assert(stream >= 0);
    bool found = false;
    uint32_t generation = 0;
    for (;;) {
        int count = getattrlistbulk(stream, &attrs, page, sizeof(page), FSOPT_ATTR_CMN_EXTENDED);
        if (count < 0) {
            perror("getattrlistbulk");
            assert(count >= 0);
        }
        if (count == 0) break;
        size_t used = 0;
        for (int i = 0; i < count; i++) {
            assert(used <= sizeof(page) - 24);
            const unsigned char *record = page + used;
            const uint32_t length = word(record);
            assert(length >= 24 && length <= sizeof(page) - used);
            used += length;
            const uint32_t mask = word(record + 4);
            size_t field = 24;
            assert(mask & ATTR_CMN_RETURNED_ATTRS);
            if (mask & ATTR_CMN_ERROR) {
                assert(length >= field + 4 && word(record + field) == 0);
                field += 4;
            }
            assert((mask & ATTR_CMN_NAME) && length >= field + 8);
            attrreference_t name;
            memcpy(&name, record + field, sizeof(name));
            assert(name.attr_dataoffset >= 0 && (size_t)name.attr_dataoffset <= length - field);
            const size_t start = field + (size_t)name.attr_dataoffset;
            assert(name.attr_length > 0 && name.attr_length <= length - start);
            assert(record[start + name.attr_length - 1] == 0);
            if (strcmp((const char *)record + start, "selected.go") != 0) continue;
            assert(!found);
            found = true;
            field += 8;
            uint32_t needed = attrs.commonattr & ~(ATTR_CMN_ERROR | ATTR_CMN_GEN_COUNT);
            assert((mask & needed) == needed && word(record + 16) == attrs.fileattr);
            const bool valid_generation = (mask & ATTR_CMN_GEN_COUNT) != 0;
            assert(start >= field + (valid_generation ? 68u : 64u));
            const unsigned char *fields = record + field;
            assert(word(fields) == (uint32_t)info->st_dev && word(fields + 4) == 1);
            assert(wide(fields + 8) == (uint64_t)info->st_birthtimespec.tv_sec);
            assert(wide(fields + 16) == (uint64_t)info->st_birthtimespec.tv_nsec);
            assert(wide(fields + 24) == (uint64_t)info->st_mtimespec.tv_sec);
            assert(wide(fields + 32) == (uint64_t)info->st_mtimespec.tv_nsec);
            assert((word(fields + 40) & 07777u) == (info->st_mode & 07777u));
            assert(word(fields + 44) == info->st_flags);
            size_t tail = 48;
            if (valid_generation) {
                generation = word(fields + tail);
                tail += 4;
            }
            assert(wide(fields + tail) == (uint64_t)info->st_ino);
            assert(wide(fields + tail + 8) == (uint64_t)info->st_size);
        }
    }
    assert(found && close(stream) == 0);
    return generation;
}

int main(int argc, char **argv) {
    assert(argc == 2);
    int root = open(argv[1], O_RDONLY | O_DIRECTORY);
    assert(root >= 0 && mkdirat(root, "contained", 0700) == 0);
    int dir = openat(root, "contained", O_RDONLY | O_DIRECTORY);
    assert(dir >= 0);
    int original = openat(dir, "selected.go", O_CREAT | O_EXCL | O_RDWR, 0600);
    assert(original >= 0 && write(original, "go!", 3) == 3);
    assert(linkat(dir, "selected.go", root, "outside", 0) == 0);
    assert(symlinkat("selected.go", dir, "link") == 0);
    struct stat saved, observed;
    assert(fstat(original, &saved) == 0);
    uint32_t first = scan(dir, &saved);
    assert(first != 0);

    int untracked = openat(root, "outside", O_RDWR);
    assert(untracked >= 0 && pwrite(untracked, "G", 1, 0) == 1);
    const struct timespec times[] = {saved.st_atimespec, saved.st_mtimespec};
    assert(futimens(untracked, times) == 0 && fstat(original, &observed) == 0);
    assert(saved.st_ino == observed.st_ino && saved.st_size == observed.st_size);
    assert(saved.st_mtimespec.tv_sec == observed.st_mtimespec.tv_sec);
    assert(saved.st_mtimespec.tv_nsec == observed.st_mtimespec.tv_nsec);
    uint32_t changed = scan(dir, &observed);
    assert(changed && changed != first);

    char *map = mmap(NULL, 3, PROT_READ | PROT_WRITE, MAP_SHARED, untracked, 0);
    assert(map != MAP_FAILED);
    map[1] = 'O';
    assert(msync(map, 3, MS_SYNC) == 0 && fstat(original, &observed) == 0);
    assert(scan(dir, &observed) == 0);
    assert(munmap(map, 3) == 0 && fstat(original, &observed) == 0);
    uint32_t unmapped = scan(dir, &observed);
    assert(unmapped && unmapped != changed);

    int replacement = openat(dir, "replacement", O_CREAT | O_EXCL | O_RDWR, 0600);
    assert(replacement >= 0 && write(replacement, "go!", 3) == 3);
    assert(renameat(dir, "replacement", dir, "selected.go") == 0);
    assert(fstat(replacement, &observed) == 0 && observed.st_ino != saved.st_ino);
    assert(scan(dir, &observed) != 0);

    assert(close(replacement) == 0 && close(untracked) == 0 && close(original) == 0);
    assert(unlinkat(dir, "selected.go", 0) == 0 && unlinkat(dir, "link", 0) == 0 && close(dir) == 0);
    assert(unlinkat(root, "outside", 0) == 0 && unlinkat(root, "contained", AT_REMOVEDIR) == 0);
    assert(close(root) == 0);
    puts("Bulk attribute proof checked equal-stat hard-link writes, writable mappings, and path replacement.");
    return 0;
}
