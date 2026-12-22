#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

static long resident(int fd, size_t size, size_t pages) {
    void *mapping = mmap(NULL, size, PROT_READ, MAP_SHARED, fd, 0);
    if (mapping == MAP_FAILED) return -1;
    unsigned char *vector = calloc(pages, 1);
    if (!vector) { munmap(mapping, size); return -1; }
    int result = mincore(mapping, size, (char *)vector);
    long count = 0;
    if (result) count = -1;
    else for (size_t i = 0; i < pages; i++) count += (vector[i] & 1) != 0;
    free(vector);
    munmap(mapping, size);
    return count;
}

/* Checking residency without reading pages prevents a successful hint from being mistaken for eviction. */
int main(int argc, char **argv) {
    if (argc != 3 || (strcmp(argv[1], "--inspect") && strcmp(argv[1], "--sync") && strcmp(argv[1], "--evict"))) return 125;
    int fd = open(argv[2], O_RDWR | O_NOFOLLOW);
    if (fd < 0) { perror("cache control open"); return 125; }
    struct stat info;
    if (fstat(fd, &info) || !S_ISREG(info.st_mode) || info.st_size <= 0) { close(fd); return 125; }
    long page_size = sysconf(_SC_PAGESIZE);
    if (page_size <= 0) { close(fd); return 125; }
    size_t size = (size_t)info.st_size;
    size_t pages = (size + (size_t)page_size - 1) / (size_t)page_size;
    long before = resident(fd, size, pages);
    if (before < 0) { close(fd); return 125; }
    int error = 0;
    if (strcmp(argv[1], "--inspect")) {
        if (fsync(fd)) error = errno;
        else if (!strcmp(argv[1], "--evict")) {
            /* Invalidate existing cached pages; disabling future caching alone leaves a restored seed warm. */
            void *mapping = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
            if (mapping == MAP_FAILED) error = errno;
            else {
                if (msync(mapping, size, MS_SYNC | MS_INVALIDATE)) error = errno;
                if (munmap(mapping, size) && !error) error = errno;
            }
        }
    }
    long after = resident(fd, size, pages);
    printf("{\"pages\":%zu,\"resident_before\":%ld,\"resident_after\":%ld,\"page_size\":%ld,\"control_error\":%d}\n", pages, before, after, page_size, error);
    close(fd);
    if (after < 0 || error) return 125;
    if (!strcmp(argv[1], "--evict") && after != 0) return 2;
    return 0;
}