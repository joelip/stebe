// Confines a host process before any app code or framework initialiser reads or writes anything.
//
// `CFFIXED_USER_HOME` redirects files but not preferences: CoreFoundation sends those to `cfprefsd`, which
// keeps them in the real ~/Library/Preferences and shares them between parallel hosts. Without the daemon and
// without write access, preferences stay in the memory of each process, which is what a replay needs.

#include <limits.h>
#include <pthread.h>
#include <pwd.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/event.h>
#include <unistd.h>

extern int sandbox_init(const char *profile, uint64_t flags, char **error);

static void append_allowed_path(char *profile, size_t size, const char *path) {
    char resolved[PATH_MAX];
    if (path == NULL || realpath(path, resolved) == NULL || strpbrk(resolved, "\"\\") != NULL) return;
    size_t used = strlen(profile);
    snprintf(profile + used, size - used, "(allow file-write* (subpath \"%s\"))", resolved);
}

/// Ends a busy or hung host when the broker was killed and could not do it.
static void *stebe_exit_with_broker(void *unused) {
    pid_t broker = getppid();
    int queue = kqueue();
    struct kevent event;
    EV_SET(&event, broker, EVFILT_PROC, EV_ADD | EV_ONESHOT, NOTE_EXIT, 0, NULL);
    if (broker == 1 || (queue >= 0 && kevent(queue, &event, 1, &event, 1, NULL) >= 0)) _exit(0);
    return NULL;
}

__attribute__((constructor(101))) static void stebe_confine_host(void) {
    unsetenv("STEBE_HOST_CONFINED");
    if (getenv("STEBE_ROLE") == NULL) return; // Only the broker sets a role.
    pthread_t watcher;
    if (pthread_create(&watcher, NULL, stebe_exit_with_broker, NULL) == 0) pthread_detach(watcher);
    const char *optOut = getenv("STEBE_NO_HOST_SANDBOX");
    if (optOut != NULL && strcmp(optOut, "1") == 0) return; // For machines where sandboxes cannot nest.

    struct passwd *user = getpwuid(getuid());
    char home[PATH_MAX];
    if (user == NULL || realpath(user->pw_dir, home) == NULL || strpbrk(home, "\"\\") != NULL) {
        fputs("stebe-host: could not find the home directory to protect\n", stderr);
        _exit(71);
    }
    char profile[8 * PATH_MAX];
    snprintf(profile, sizeof(profile),
             "(version 1)(allow default)"
             "(deny mach-lookup (global-name \"com.apple.cfprefsd.agent\") (global-name \"com.apple.cfprefsd.daemon\"))"
             "(deny network-outbound (remote ip))"
             "(deny file-write* (subpath \"%s\"))"
             // Other apps' data must never end up in an export.
             "(deny file-read* (subpath \"%s/Library/Group Containers\") (subpath \"%s/Library/Containers\"))",
             home, home, home);
    append_allowed_path(profile, sizeof(profile), getenv("STEBE_EXPORT_OUTPUT_DIR"));
    append_allowed_path(profile, sizeof(profile), getenv("CFFIXED_USER_HOME"));
    append_allowed_path(profile, sizeof(profile), getenv("TMPDIR"));

    char *error = NULL;
    if (sandbox_init(profile, 0, &error) != 0) {
        fprintf(stderr, "stebe-host: could not enter the sandbox: %s\n", error != NULL ? error : "unknown error");
        _exit(71);
    }
    setenv("STEBE_HOST_CONFINED", "1", 1); // From here on, preferences stay in this process.
}
