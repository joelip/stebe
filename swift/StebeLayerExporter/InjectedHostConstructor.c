// Runs when dyld loads StebeKit, before the application's own `main`.
// Only the injected engine sets STEBE_INJECTED. Hosts that link StebeKit start it from their entry point.
#include <stdlib.h>

extern void stebe_injected_host_bootstrap(void);

__attribute__((constructor)) static void stebe_injected_host_constructor(void) {
    if (getenv("STEBE_INJECTED") != NULL) stebe_injected_host_bootstrap();
}
