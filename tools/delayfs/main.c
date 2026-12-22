/*
 * A passthrough filesystem that sleeps before selected callbacks, so native
 * benchmarks can model slow storage. It targets the libfuse 2 API because macFUSE's libfuse 3 headers
 * replace struct stat with Darwin-specific types.
 *
 * Build: cc -O2 -Wall -D_FILE_OFFSET_BITS=64 -I/usr/local/include/fuse main.c -L/usr/local/lib -lfuse -o delayfs
 * Run:   DELAY_FSYNC_US=20000 ./delayfs BACKING MOUNTPOINT -o backend=kext,noappledouble
 *
 * Use the kernel extension backend. The FSKit backend reports fsync and
 * F_FULLFSYNC as complete without calling fs_fsync, so it cannot model a slow
 * durable write. noappledouble keeps Finder metadata files out of the backing
 * directory. tools/performance-native.sh mounts and unmounts it for the
 * benchmark batches.
 */
#define FUSE_USE_VERSION 26
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <fuse.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/attr.h>
#include <sys/stat.h>
#include <sys/xattr.h>
#include <unistd.h>

static const char *root;
static useconds_t delay_open, delay_getattr, delay_read, delay_write, delay_fsync;

static void backing(char *out, const char *path) { snprintf(out, PATH_MAX, "%s%s", root, path); }
static void pause_for(useconds_t delay) { if (delay) usleep(delay); }
static int result(int value) { return value == -1 ? -errno : 0; }

static useconds_t microseconds(const char *name) {
    const char *value = getenv(name);
    return value ? (useconds_t)strtoul(value, NULL, 10) : 0;
}

static int fs_getattr(const char *path, struct stat *info) {
    char file[PATH_MAX]; backing(file, path);
    pause_for(delay_getattr);
    return result(lstat(file, info));
}

static int fs_fgetattr(const char *path, struct stat *info, struct fuse_file_info *handle) {
    pause_for(delay_getattr);
    return result(fstat((int)handle->fh, info));
}

static int fs_readdir(const char *path, void *buffer, fuse_fill_dir_t fill, off_t offset, struct fuse_file_info *handle) {
    char file[PATH_MAX]; backing(file, path);
    DIR *directory = opendir(file);
    if (!directory) return -errno;
    struct dirent *entry;
    while ((entry = readdir(directory))) fill(buffer, entry->d_name, NULL, 0);
    closedir(directory);
    return 0;
}

static int fs_open(const char *path, struct fuse_file_info *handle) {
    char file[PATH_MAX]; backing(file, path);
    pause_for(delay_open);
    int fd = open(file, handle->flags);
    if (fd == -1) return -errno;
    handle->fh = fd;
    return 0;
}

static int fs_create(const char *path, mode_t mode, struct fuse_file_info *handle) {
    char file[PATH_MAX]; backing(file, path);
    pause_for(delay_open);
    int fd = open(file, handle->flags | O_CREAT, mode);
    if (fd == -1) return -errno;
    handle->fh = fd;
    return 0;
}

static int fs_read(const char *path, char *buffer, size_t size, off_t offset, struct fuse_file_info *handle) {
    pause_for(delay_read);
    ssize_t count = pread((int)handle->fh, buffer, size, offset);
    return count == -1 ? -errno : (int)count;
}

static int fs_write(const char *path, const char *buffer, size_t size, off_t offset, struct fuse_file_info *handle) {
    pause_for(delay_write);
    ssize_t count = pwrite((int)handle->fh, buffer, size, offset);
    return count == -1 ? -errno : (int)count;
}

static int fs_fsync(const char *path, int datasync, struct fuse_file_info *handle) {
    pause_for(delay_fsync);
    return result(fsync((int)handle->fh));
}

static int fs_release(const char *path, struct fuse_file_info *handle) { close((int)handle->fh); return 0; }
static int fs_ftruncate(const char *path, off_t size, struct fuse_file_info *handle) { return result(ftruncate((int)handle->fh, size)); }

static int fs_truncate(const char *path, off_t size) { char file[PATH_MAX]; backing(file, path); return result(truncate(file, size)); }
static int fs_unlink(const char *path) { char file[PATH_MAX]; backing(file, path); return result(unlink(file)); }
static int fs_mkdir(const char *path, mode_t mode) { char file[PATH_MAX]; backing(file, path); return result(mkdir(file, mode)); }
static int fs_rmdir(const char *path) { char file[PATH_MAX]; backing(file, path); return result(rmdir(file)); }
static int fs_chmod(const char *path, mode_t mode) { char file[PATH_MAX]; backing(file, path); return result(chmod(file, mode)); }
static int fs_chown(const char *path, uid_t user, gid_t group) { char file[PATH_MAX]; backing(file, path); return result(lchown(file, user, group)); }
static int fs_chflags(const char *path, uint32_t flags) { char file[PATH_MAX]; backing(file, path); return result(lchflags(file, flags)); }
static int fs_access(const char *path, int mode) { char file[PATH_MAX]; backing(file, path); return result(access(file, mode)); }

static int fs_rename(const char *from, const char *to) {
    char source[PATH_MAX], target[PATH_MAX];
    backing(source, from); backing(target, to);
    return result(rename(source, target));
}

static int fs_utimens(const char *path, const struct timespec times[2]) {
    char file[PATH_MAX]; backing(file, path);
    return result(utimensat(AT_FDCWD, file, times, AT_SYMLINK_NOFOLLOW));
}

/*
 * macOS writes extended attributes (such as com.apple.provenance) and the
 * creation time on files that shells and editors create. Without these
 * callbacks those writes fail with ENOSYS and the whole file creation fails.
 */
static int fs_setxattr(const char *path, const char *name, const char *value, size_t size, int flags, uint32_t position) {
    char file[PATH_MAX]; backing(file, path);
    return result(setxattr(file, name, value, size, position, flags | XATTR_NOFOLLOW));
}

static int fs_getxattr(const char *path, const char *name, char *value, size_t size, uint32_t position) {
    char file[PATH_MAX]; backing(file, path);
    ssize_t count = getxattr(file, name, value, size, position, XATTR_NOFOLLOW);
    return count == -1 ? -errno : (int)count;
}

static int fs_listxattr(const char *path, char *names, size_t size) {
    char file[PATH_MAX]; backing(file, path);
    ssize_t count = listxattr(file, names, size, XATTR_NOFOLLOW);
    return count == -1 ? -errno : (int)count;
}

static int fs_removexattr(const char *path, const char *name) {
    char file[PATH_MAX]; backing(file, path);
    return result(removexattr(file, name, XATTR_NOFOLLOW));
}

static int fs_setcrtime(const char *path, const struct timespec *time) {
    char file[PATH_MAX]; backing(file, path);
    struct attrlist list;
    memset(&list, 0, sizeof list);
    list.bitmapcount = ATTR_BIT_MAP_COUNT;
    list.commonattr = ATTR_CMN_CRTIME;
    return result(setattrlist(file, &list, (void *)time, sizeof *time, FSOPT_NOFOLLOW));
}

static const struct fuse_operations operations = {
    .getattr = fs_getattr, .fgetattr = fs_fgetattr, .readdir = fs_readdir,
    .open = fs_open, .create = fs_create, .read = fs_read, .write = fs_write,
    .fsync = fs_fsync, .release = fs_release, .truncate = fs_truncate, .ftruncate = fs_ftruncate,
    .unlink = fs_unlink, .mkdir = fs_mkdir, .rmdir = fs_rmdir, .rename = fs_rename,
    .chmod = fs_chmod, .utimens = fs_utimens, .access = fs_access,
    .setxattr = fs_setxattr, .getxattr = fs_getxattr, .listxattr = fs_listxattr,
    .removexattr = fs_removexattr, .setcrtime = fs_setcrtime, .chown = fs_chown, .chflags = fs_chflags,
};

int main(int argc, char *argv[]) {
    if (argc < 3) { fprintf(stderr, "usage: delayfs BACKING MOUNTPOINT [fuse options]\n"); return 2; }
    root = realpath(argv[1], NULL);
    if (!root) { perror("delayfs backing directory"); return 2; }
    delay_open = microseconds("DELAY_OPEN_US");
    delay_getattr = microseconds("DELAY_GETATTR_US");
    delay_read = microseconds("DELAY_READ_US");
    delay_write = microseconds("DELAY_WRITE_US");
    delay_fsync = microseconds("DELAY_FSYNC_US");
    /* fuse_main parses the mount point and options, so the backing directory is dropped from its arguments. */
    argv[1] = argv[0];
    return fuse_main(argc - 1, argv + 1, &operations, NULL);
}
