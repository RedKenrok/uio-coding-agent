// This library records every call with which a process changes the disk. It is loaded into uio with DYLD_INSERT_LIBRARIES and writes one line per call to the file that WRITE_TRACE names: process, nanoseconds, operation, bytes and path, with tabs between them. It records no content. Programs that macOS protects, such as sandbox-exec, drop the variable, so their own writes are not in the trace.
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/clonefile.h>
#include <sys/param.h>
#include <sys/stat.h>
#include <sys/uio.h>
#include <time.h>
#include <unistd.h>

// INTERPOSE makes every other image call replacement instead of original.
#define INTERPOSE(replacement, original) \
  __attribute__((used)) static struct { const void *new_function; const void *old_function; } interpose_##original \
  __attribute__((section("__DATA,__interpose"))) = { (const void *)(unsigned long)&replacement, (const void *)(unsigned long)&original };

// trace_descriptor is the open trace file, or -1 when nothing is traced.
static int trace_descriptor = -1;

// open_trace opens the trace file before the program starts. The descriptor closes on exec, because each program opens its own.
__attribute__((constructor)) static void open_trace(void) {
  const char *path = getenv("WRITE_TRACE");
  if (path) trace_descriptor = open(path, O_WRONLY | O_APPEND | O_CREAT | O_CLOEXEC, 0600);
}

// record_path adds one line to the trace. A line goes out in one write, so lines of several threads and processes do not mix.
static void record_path(const char *operation, long long bytes, const char *path) {
  if (trace_descriptor < 0) return;
  int saved_error = errno;
  char line[MAXPATHLEN + 128];
  int length = snprintf(line, sizeof line, "%d\t%llu\t%s\t%lld\t%s\n", getpid(), clock_gettime_nsec_np(CLOCK_UPTIME_RAW), operation, bytes, path ? path : "");
  if (length > 0 && length < (int)sizeof line) write(trace_descriptor, line, (size_t)length);
  errno = saved_error;
}

// record_path_at adds a line for a path that a call gave relative to an open folder, or to the current folder with AT_FDCWD. The trace always holds the whole path, so that all lines of one file belong together.
static void record_path_at(const char *operation, int directory, const char *path) {
  if (trace_descriptor < 0) return;
  int saved_error = errno;
  char folder[MAXPATHLEN], whole[2 * MAXPATHLEN];
  int known = path[0] != '/' && (directory == AT_FDCWD ? getcwd(folder, sizeof folder) != NULL : fcntl(directory, F_GETPATH, folder) == 0);
  if (known) snprintf(whole, sizeof whole, "%s/%s", folder, path);
  record_path(operation, 0, known ? whole : path);
  errno = saved_error;
}

// record_descriptor adds a line for an operation on an open regular file. Pipes, sockets and terminals do not reach the disk.
static void record_descriptor(const char *operation, long long bytes, int descriptor) {
  if (trace_descriptor < 0 || descriptor == trace_descriptor) return;
  int saved_error = errno;
  struct stat status;
  char path[MAXPATHLEN];
  if (fstat(descriptor, &status) == 0 && (S_ISREG(status.st_mode) || S_ISDIR(status.st_mode)) && fcntl(descriptor, F_GETPATH, path) == 0) record_path(operation, bytes, path);
  errno = saved_error;
}

// record_write adds a line for a write, and one more when it ends a commit of SQLite. SQLite writes a header of 24 bytes before each page in the write-ahead log. Bytes 4 to 7 hold the size of the database in the last header of a commit, and zero in the others.
static void record_write(ssize_t written, int descriptor, const void *buffer) {
  if (trace_descriptor < 0 || written <= 0) return;
  record_descriptor("write", written, descriptor);
  const unsigned char *header = buffer;
  char path[MAXPATHLEN];
  if (written != 24 || !(header[4] | header[5] | header[6] | header[7])) return;
  int saved_error = errno;
  size_t length = fcntl(descriptor, F_GETPATH, path) == 0 ? strlen(path) : 0;
  if (length > 4 && strcmp(path + length - 4, "-wal") == 0) record_path("commit", 0, path);
  errno = saved_error;
}

// write_nocancel is the form of write that the C library uses for its own buffered output.
extern ssize_t write_nocancel(int descriptor, const void *buffer, size_t size) __asm("_write$NOCANCEL");

// traced_write_nocancel records a successful write of buffered output, such as that of Git.
static ssize_t traced_write_nocancel(int descriptor, const void *buffer, size_t size) {
  ssize_t written = write_nocancel(descriptor, buffer, size);
  record_write(written, descriptor, buffer);
  return written;
}
INTERPOSE(traced_write_nocancel, write_nocancel)

// traced_write records a successful write.
static ssize_t traced_write(int descriptor, const void *buffer, size_t size) {
  ssize_t written = write(descriptor, buffer, size);
  record_write(written, descriptor, buffer);
  return written;
}
INTERPOSE(traced_write, write)

// traced_pwrite records a successful write at a position, which SQLite uses for the database and its log.
static ssize_t traced_pwrite(int descriptor, const void *buffer, size_t size, off_t offset) {
  ssize_t written = pwrite(descriptor, buffer, size, offset);
  record_write(written, descriptor, buffer);
  return written;
}
INTERPOSE(traced_pwrite, pwrite)

// traced_writev records a successful write of several buffers.
static ssize_t traced_writev(int descriptor, const struct iovec *buffers, int count) {
  ssize_t written = writev(descriptor, buffers, count);
  if (written > 0) record_descriptor("write", written, descriptor);
  return written;
}
INTERPOSE(traced_writev, writev)

// traced_fsync records a flush to the drive, which may keep the data in its own cache.
static int traced_fsync(int descriptor) {
  int result = fsync(descriptor);
  record_descriptor("fsync", 0, descriptor);
  return result;
}
INTERPOSE(traced_fsync, fsync)

// traced_fcntl records the flushes that only fcntl offers: F_FULLFSYNC also empties the cache of the drive, and F_BARRIERFSYNC only keeps the order.
static int traced_fcntl(int descriptor, int command, ...) {
  va_list arguments;
  va_start(arguments, command);
  void *argument = va_arg(arguments, void *);
  va_end(arguments);
  int result = fcntl(descriptor, command, argument);
  if (command == F_FULLFSYNC) record_descriptor("fullfsync", 0, descriptor);
  if (command == F_BARRIERFSYNC) record_descriptor("barrierfsync", 0, descriptor);
  return result;
}
INTERPOSE(traced_fcntl, fcntl)

// traced_ftruncate records a change of the size of a file.
static int traced_ftruncate(int descriptor, off_t size) {
  int result = ftruncate(descriptor, size);
  if (result == 0) record_descriptor("truncate", size, descriptor);
  return result;
}
INTERPOSE(traced_ftruncate, ftruncate)

// traced_open records the creation of a file.
static int traced_open(const char *path, int flags, ...) {
  va_list arguments;
  va_start(arguments, flags);
  int mode = va_arg(arguments, int);
  va_end(arguments);
  int creates = (flags & O_CREAT) && access(path, F_OK) != 0;
  int descriptor = open(path, flags, mode);
  if (descriptor >= 0 && creates) record_descriptor("create", 0, descriptor);
  return descriptor;
}
INTERPOSE(traced_open, open)

// traced_openat records the creation of a file below an open directory.
static int traced_openat(int directory, const char *path, int flags, ...) {
  va_list arguments;
  va_start(arguments, flags);
  int mode = va_arg(arguments, int);
  va_end(arguments);
  int creates = (flags & O_CREAT) && faccessat(directory, path, F_OK, 0) != 0;
  int descriptor = openat(directory, path, flags, mode);
  if (descriptor >= 0 && creates) record_descriptor("create", 0, descriptor);
  return descriptor;
}
INTERPOSE(traced_openat, openat)

// traced_rename records a file that takes the place of another.
static int traced_rename(const char *from, const char *to) {
  int result = rename(from, to);
  if (result == 0) record_path_at("rename", AT_FDCWD, to);
  return result;
}
INTERPOSE(traced_rename, rename)

// traced_renameat records the same between open folders.
static int traced_renameat(int from_directory, const char *from, int to_directory, const char *to) {
  int result = renameat(from_directory, from, to_directory, to);
  if (result == 0) record_path_at("rename", to_directory, to);
  return result;
}
INTERPOSE(traced_renameat, renameat)

// traced_unlink records the removal of a file.
static int traced_unlink(const char *path) {
  int result = unlink(path);
  if (result == 0) record_path_at("unlink", AT_FDCWD, path);
  return result;
}
INTERPOSE(traced_unlink, unlink)

// traced_unlinkat records the removal of a file or folder below an open folder.
static int traced_unlinkat(int directory, const char *path, int flags) {
  int result = unlinkat(directory, path, flags);
  if (result == 0) record_path_at("unlink", directory, path);
  return result;
}
INTERPOSE(traced_unlinkat, unlinkat)

// traced_rmdir records the removal of a folder.
static int traced_rmdir(const char *path) {
  int result = rmdir(path);
  if (result == 0) record_path_at("unlink", AT_FDCWD, path);
  return result;
}
INTERPOSE(traced_rmdir, rmdir)

// traced_mkdir records a new folder.
static int traced_mkdir(const char *path, mode_t mode) {
  int result = mkdir(path, mode);
  if (result == 0) record_path_at("mkdir", AT_FDCWD, path);
  return result;
}
INTERPOSE(traced_mkdir, mkdir)

// traced_mkdirat records a new folder below an open folder.
static int traced_mkdirat(int directory, const char *path, mode_t mode) {
  int result = mkdirat(directory, path, mode);
  if (result == 0) record_path_at("mkdir", directory, path);
  return result;
}
INTERPOSE(traced_mkdirat, mkdirat)

// traced_symlink records a new symbolic link.
static int traced_symlink(const char *target, const char *path) {
  int result = symlink(target, path);
  if (result == 0) record_path_at("symlink", AT_FDCWD, path);
  return result;
}
INTERPOSE(traced_symlink, symlink)

// traced_link records a second name for a file, with which Git moves an object into place.
static int traced_link(const char *from, const char *to) {
  int result = link(from, to);
  if (result == 0) record_path_at("link", AT_FDCWD, to);
  return result;
}
INTERPOSE(traced_link, link)

// traced_linkat records the same between open folders.
static int traced_linkat(int from_directory, const char *from, int to_directory, const char *to, int flags) {
  int result = linkat(from_directory, from, to_directory, to, flags);
  if (result == 0) record_path_at("link", to_directory, to);
  return result;
}
INTERPOSE(traced_linkat, linkat)

// traced_clonefile records a copy that shares its blocks with the original.
static int traced_clonefile(const char *from, const char *to, uint32_t flags) {
  int result = clonefile(from, to, flags);
  if (result == 0) record_path_at("clone", AT_FDCWD, to);
  return result;
}
INTERPOSE(traced_clonefile, clonefile)
