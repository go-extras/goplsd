#include <assert.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/attr.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

static uint32_t word(const unsigned char *p) {
    uint32_t out;
    memcpy(&out, p, sizeof(out));
    return out;
}

static uint64_t wide(const unsigned char *p) {
    uint64_t out;
    memcpy(&out, p, sizeof(out));
    return out;
}

static uint32_t sample(int dir, const struct stat *info) {
    unsigned char record[92] = {0};
    struct attrlist attrs = {
        .bitmapcount = ATTR_BIT_MAP_COUNT,
        .commonattr = ATTR_CMN_RETURNED_ATTRS | ATTR_CMN_DEVID | ATTR_CMN_OBJTYPE |
            ATTR_CMN_CRTIME | ATTR_CMN_MODTIME | ATTR_CMN_ACCESSMASK |
            ATTR_CMN_FLAGS | ATTR_CMN_GEN_COUNT | ATTR_CMN_FILEID,
        .fileattr = ATTR_FILE_DATALENGTH,
    };
    assert(getattrlistat(dir, "selected.go", &attrs, record, sizeof(record),
                         FSOPT_ATTR_CMN_EXTENDED | FSOPT_NOFOLLOW) == 0);
    assert(word(record + 4) == attrs.commonattr && word(record + 16) == attrs.fileattr);
    assert(word(record) == sizeof(record));
    assert(word(record + 24) == (uint32_t)info->st_dev && word(record + 28) == 1);
    assert(wide(record + 32) == (uint64_t)info->st_birthtimespec.tv_sec);
    assert(wide(record + 40) == (uint64_t)info->st_birthtimespec.tv_nsec);
    assert(wide(record + 48) == (uint64_t)info->st_mtimespec.tv_sec);
    assert(wide(record + 56) == (uint64_t)info->st_mtimespec.tv_nsec);
    assert((word(record + 64) & 07777u) == (info->st_mode & 07777u));
    assert(wide(record + 76) == (uint64_t)info->st_ino);
    assert(wide(record + 84) == (uint64_t)info->st_size);
    return word(record + 72);
}

int main(int argc, char **argv) {
    assert(argc == 2);
    int root = open(argv[1], O_RDONLY | O_DIRECTORY);
    assert(root >= 0);
    assert(mkdirat(root, "contained", 0700) == 0);
    int dir = openat(root, "contained", O_RDONLY | O_DIRECTORY);
    assert(dir >= 0);
    int original = openat(dir, "selected.go", O_CREAT | O_EXCL | O_RDWR, 0600);
    assert(original >= 0 && write(original, "go!", 3) == 3);
    assert(linkat(dir, "selected.go", root, "outside", 0) == 0);
    struct stat saved, observed;
    assert(fstat(original, &saved) == 0);
    uint32_t first = sample(dir, &saved);
    assert(first != 0);

    int untracked = openat(root, "outside", O_RDWR);
    assert(untracked >= 0 && pwrite(untracked, "G", 1, 0) == 1);
    const struct timespec times[] = {saved.st_atimespec, saved.st_mtimespec};
    assert(futimens(untracked, times) == 0 && fstat(original, &observed) == 0);
    assert(saved.st_ino == observed.st_ino && saved.st_size == observed.st_size);
    assert(saved.st_mtimespec.tv_sec == observed.st_mtimespec.tv_sec);
    assert(saved.st_mtimespec.tv_nsec == observed.st_mtimespec.tv_nsec);
    uint32_t changed = sample(dir, &observed);
    assert(changed && changed != first);

    char *map = mmap(NULL, 3, PROT_READ | PROT_WRITE, MAP_SHARED, untracked, 0);
    assert(map != MAP_FAILED);
    map[1] = 'O';
    assert(msync(map, 3, MS_SYNC) == 0 && fstat(original, &observed) == 0);
    assert(sample(dir, &observed) == 0);
    assert(munmap(map, 3) == 0 && fstat(original, &observed) == 0);
    uint32_t unmapped = sample(dir, &observed);
    assert(unmapped && unmapped != changed);

    int replacement = openat(dir, "replacement", O_CREAT | O_EXCL | O_RDWR, 0600);
    assert(replacement >= 0 && write(replacement, "go!", 3) == 3);
    assert(renameat(dir, "replacement", dir, "selected.go") == 0);
    assert(fstat(replacement, &observed) == 0 && observed.st_ino != saved.st_ino);
    assert(sample(dir, &observed) != 0);

    assert(close(replacement) == 0 && close(untracked) == 0 && close(original) == 0);
    assert(unlinkat(dir, "selected.go", 0) == 0 && close(dir) == 0);
    assert(unlinkat(root, "outside", 0) == 0 && unlinkat(root, "contained", AT_REMOVEDIR) == 0);
    assert(close(root) == 0);
    puts("Descriptor-relative attribute proof checked equal-stat hard-link writes, writable mappings, and path replacement.");
    return 0;
}
