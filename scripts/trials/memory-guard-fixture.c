/* Inert provider, sibling, intermediate and allocator for the CI fixture. */
#define _DEFAULT_SOURCE
#include <errno.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/resource.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

enum { MIB = 1024 * 1024, BATCH = 2 * MIB, ALLOCATION = 126 * MIB };

static int allocate(void) {
    struct rlimit cap = {128 * MIB, 128 * MIB};
    if (setrlimit(RLIMIT_AS, &cap) || signal(SIGTERM, SIG_IGN) == SIG_ERR)
        return 2;
    volatile unsigned char *pages = mmap(NULL, ALLOCATION, PROT_READ | PROT_WRITE,
                                         MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    long page_size = sysconf(_SC_PAGESIZE);
    if (pages == MAP_FAILED || page_size <= 0)
        return 2;
    for (long end = BATCH; end <= ALLOCATION; end += BATCH) {
        for (long offset = end - BATCH; offset < end; offset += page_size)
            pages[offset] = 1;
        printf("allocated %ld\n", end / MIB);
        struct timespec pause = {0, 200000000};
        if (nanosleep(&pause, NULL))
            return 2;
    }
    // The address-space cap and fixed ramp also apply when the guard is off.
    for (;;)
        pause();
}

static int sibling(int input, int output) {
    char ping;
    while (read(input, &ping, 1) == 1) {
        if (ping != 'p' || write(output, "p", 1) != 1)
            return 2;
    }
    return 0;
}

static int intermediate(const char *path) {
    pid_t allocator = fork();
    if (allocator < 0)
        return 2;
    if (allocator == 0) {
        execl(path, path, "--allocate", (char *)NULL);
        _exit(2);
    }
    int status;
    pid_t waited;
    do {
        waited = waitpid(allocator, &status, 0);
    } while (waited < 0 && errno == EINTR);
    if (waited != allocator || !WIFSIGNALED(status) || WTERMSIG(status) != SIGKILL)
        return 2;
    return 0;
}

int main(int argc, char **argv) {
    if (setvbuf(stdout, NULL, _IOLBF, 0))
        return 2;
    if (argc != 2)
        return 2;
    if (!strcmp(argv[1], "--allocate"))
        return allocate();
    int ping[2], pong[2];
    if (pipe(ping) || pipe(pong))
        return 2;
    pid_t sibling_pid = fork();
    if (sibling_pid < 0)
        return 2;
    if (sibling_pid == 0) {
        close(ping[1]);
        close(pong[0]);
        _exit(sibling(ping[0], pong[1]));
    }
    close(ping[0]);
    close(pong[1]);
    puts("ready");
    char command[32];
    pid_t middle = 0;
    while (fgets(command, sizeof(command), stdin)) {
        if (!strcmp(command, "go\n") && !middle) {
            middle = fork();
            if (middle < 0)
                return 2;
            if (middle == 0) {
                close(ping[1]);
                close(pong[0]);
                _exit(intermediate(argv[1]));
            }
            int status;
            pid_t waited;
            do {
                waited = waitpid(middle, &status, 0);
            } while (waited < 0 && errno == EINTR);
            if (waited != middle || !WIFEXITED(status) || WEXITSTATUS(status) != 0)
                return 2;
            puts("allocator stopped");
        } else if (!strcmp(command, "ping\n")) {
            char reply;
            if (write(ping[1], "p", 1) != 1 || read(pong[0], &reply, 1) != 1 || reply != 'p')
                return 2;
            puts("provider pong");
            puts("sibling pong");
        } else if (!strcmp(command, "quit\n")) {
            close(ping[1]);
            close(pong[0]);
            int status;
            if (waitpid(sibling_pid, &status, 0) != sibling_pid ||
                !WIFEXITED(status) || WEXITSTATUS(status) != 0)
                return 2;
            return 0;
        } else {
            return 2;
        }
    }
    return 2;
}
