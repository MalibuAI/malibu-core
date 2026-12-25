/*
 * malibu-classifier-launcher: the only entrypoint of the TEE classifier image
 * (deploy/tee-classifier/README.md).
 *
 * llama-server reads many settings from the environment (LLAMA_ARG_*, and
 * others) and has flags that must never be on inside the enclave (tools,
 * tunnels, slot saving, a web UI, model downloads). This launcher accepts
 * only the numeric sizing flags below, each exactly once, and execs
 * llama-server with a fixed argument list and an EMPTY environment, so no
 * command or env value can turn any of those on. (The Dockerfile also stops
 * llama.cpp from reading config.ini files; an `entrypoint` override that
 * skips this launcher must be refused by the compose checker.)
 *
 *   malibu-classifier-launcher --port P --threads T --threads-batch TB
 *       --ctx-size C --parallel NP --batch-size B --ubatch-size UB
 *   malibu-classifier-launcher --version | --list-devices
 *
 * Exit 64 on any other argument (nothing is started).
 */
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#ifndef SERVER_PATH
#define SERVER_PATH "/opt/llama/llama-server"
#endif
#ifndef LAUNCH_DIR
#define LAUNCH_DIR "/"
#endif
#ifndef MODEL_PATH
#define MODEL_PATH "/models/llama-guard-3-1b-q8_0.gguf"
#endif

struct opt {
    const char *name;
    long min;
    long max;
    const char *value;
};

static struct opt opts[] = {
    {"--port", 1024, 65535, NULL},
    {"--threads", 1, 256, NULL},
    {"--threads-batch", 1, 256, NULL},
    {"--ctx-size", 256, 131072, NULL},
    {"--parallel", 1, 64, NULL},
    {"--batch-size", 16, 131072, NULL},
    {"--ubatch-size", 16, 131072, NULL},
};
#define NOPTS (sizeof(opts) / sizeof(opts[0]))

static int usage(const char *why) {
    fprintf(stderr, "malibu-classifier-launcher: %s\n", why);
    return 64;
}

/* Plain decimal, no sign, no leading zero, within [min, max]. */
static int valid_number(const char *s, long min, long max) {
    size_t n = strlen(s);
    if (n == 0 || n > 7 || (s[0] == '0' && n > 1)) return 0;
    for (size_t i = 0; i < n; i++)
        if (s[i] < '0' || s[i] > '9') return 0;
    long v = strtol(s, NULL, 10);
    return v >= min && v <= max;
}

static int run(char *const argv[]) {
    char *const envp[] = {NULL};
    /* ggml also loads backend modules from the working directory. "/" holds
       none whatever working_dir a compose file sets; mounts are kept out by
       the compose key allowlist, not by this. */
    if (chdir(LAUNCH_DIR) != 0) {
        fprintf(stderr, "malibu-classifier-launcher: chdir failed: %s\n", strerror(errno));
        return 127;
    }
    execve(SERVER_PATH, argv, envp);
    fprintf(stderr, "malibu-classifier-launcher: exec failed: %s\n", strerror(errno));
    return 127;
}

int main(int argc, char **argv) {
    if (argc == 2 && strcmp(argv[1], "--version") == 0) {
        char *const a[] = {SERVER_PATH, "--version", NULL};
        return run(a);
    }
    if (argc == 2 && strcmp(argv[1], "--list-devices") == 0) {
        char *const a[] = {SERVER_PATH, "--list-devices", NULL};
        return run(a);
    }
    if (argc != 1 + 2 * (int)NOPTS) return usage("expected exactly the sizing flags, each once");
    for (int i = 1; i < argc; i += 2) {
        struct opt *o = NULL;
        for (size_t j = 0; j < NOPTS; j++)
            if (strcmp(argv[i], opts[j].name) == 0) o = &opts[j];
        if (o == NULL) return usage("unknown flag");
        if (o->value != NULL) return usage("flag given twice");
        if (!valid_number(argv[i + 1], o->min, o->max)) return usage("value out of range");
        o->value = argv[i + 1];
    }
    if (strtol(opts[6].value, NULL, 10) > strtol(opts[5].value, NULL, 10))
        return usage("--ubatch-size must not exceed --batch-size");

    char *const a[] = {
        SERVER_PATH,
        "--model", MODEL_PATH,
        "--alias", "llama-guard-3-1b",
        "--host", "0.0.0.0",
        "--port", (char *)opts[0].value,
        "--threads", (char *)opts[1].value,
        "--threads-batch", (char *)opts[2].value,
        "--ctx-size", (char *)opts[3].value,
        "--parallel", (char *)opts[4].value,
        "--batch-size", (char *)opts[5].value,
        "--ubatch-size", (char *)opts[6].value,
        "--no-webui",
        "--no-slots",
        "--offline",
        "--cache-ram", "0",
        "--fit", "off",
        "--log-disable",
        NULL,
    };
    return run(a);
}
