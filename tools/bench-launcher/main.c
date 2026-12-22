#define _GNU_SOURCE
#include <errno.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <string.h>
#include <stdlib.h>
#include <sys/resource.h>
#include <sys/wait.h>
#include <unistd.h>

extern char **environ;
static volatile sig_atomic_t child_pid;
static void forward(int signal_number) {
    if (child_pid > 0) kill((pid_t)child_pid, signal_number);
}

/* A fresh, tiny executable prevents the recorder's heap from contaminating the child's inherited high-water mark. */
int main(int argc, char **argv) {
    if (argc < 2) return 125;
    if ((argc == 3 && strcmp(argv[1], "--allocate") == 0) ||
        (argc == 4 && strcmp(argv[1], "--allocate-descendant") == 0)) {
        long megabytes = strtol(argv[2], NULL, 10);
        if (megabytes < 1 || megabytes > 256) return 125;
        size_t count = (size_t)megabytes * 1024 * 1024;
        volatile unsigned char *memory = malloc(count);
        if (!memory) return 125;
        for (size_t i = 0; i < count; i += 4096) memory[i] = 1;
        long long descendant_bytes = 0;
        if (argc == 4) {
            long child_megabytes = strtol(argv[3], NULL, 10);
            if (child_megabytes < 1 || child_megabytes > 256) return 125;
            pid_t descendant = fork();
            if (descendant < 0) return 125;
            if (descendant == 0) {
                size_t child_count = (size_t)child_megabytes * 1024 * 1024;
                volatile unsigned char *child_memory = malloc(child_count);
                if (!child_memory) _exit(125);
                for (size_t i = 0; i < child_count; i += 4096) child_memory[i] = 1;
                _exit(0);
            }
            struct rusage descendant_usage;
            int descendant_status;
            while (wait4(descendant, &descendant_status, 0, &descendant_usage) < 0) {
                if (errno != EINTR) return 125;
            }
            if (!WIFEXITED(descendant_status) || WEXITSTATUS(descendant_status) != 0) return 125;
            descendant_bytes = descendant_usage.ru_maxrss;
        }
        struct rusage self;
        if (getrusage(RUSAGE_SELF, &self)) return 125;
        long long bytes = self.ru_maxrss;
        if (argc == 4) printf("%lld %lld\n", bytes, descendant_bytes);
        else printf("%lld\n", bytes);
        free((void *)memory);
        return 0;
    }
    struct sigaction action = {0};
    action.sa_handler = forward;
    sigemptyset(&action.sa_mask);
    sigaction(SIGTERM, &action, NULL);
    sigaction(SIGINT, &action, NULL);
    sigaction(SIGHUP, &action, NULL);
    sigset_t blocked, original;
    sigemptyset(&blocked);
    sigaddset(&blocked, SIGTERM);
    sigaddset(&blocked, SIGINT);
    sigaddset(&blocked, SIGHUP);
    sigprocmask(SIG_BLOCK, &blocked, &original);
    posix_spawnattr_t attributes;
    posix_spawnattr_init(&attributes);
    posix_spawnattr_setsigmask(&attributes, &original);
    posix_spawnattr_setflags(&attributes, POSIX_SPAWN_SETSIGMASK);
    pid_t child;
    int error = posix_spawn(&child, argv[1], NULL, &attributes, argv + 1, environ);
    posix_spawnattr_destroy(&attributes);
    if (error) { fprintf(stderr, "launcher spawn error: %d\n", error); return 125; }
    child_pid = child;
    sigprocmask(SIG_SETMASK, &original, NULL);
    int status;
    struct rusage usage;
    while (wait4(child, &status, 0, &usage) < 0) {
        if (errno != EINTR) return 125;
    }
    long long bytes = usage.ru_maxrss;
    fprintf(stderr, "uio: launcher child maxrss: %lld\n", bytes);
    if (WIFEXITED(status)) return WEXITSTATUS(status);
    if (WIFSIGNALED(status)) return 128 + WTERMSIG(status);
    return 125;
}