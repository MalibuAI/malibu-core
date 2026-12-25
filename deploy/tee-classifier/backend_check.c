/*
 * backend-check: built only into the `backend-check` stage of the classifier
 * Dockerfile (never into the runtime image). It loads the ggml backends the
 * way llama-server does (modules next to the executable) and exits 0 only if
 * a CPU backend loaded, printing which devices it found. ci.yml runs it on
 * every classifier change, since the image without weights cannot start the
 * server itself.
 */
#include <stdio.h>

#include "ggml-backend.h"

int main(void) {
    ggml_backend_load_all();
    int cpu = 0;
    size_t n = ggml_backend_dev_count();
    for (size_t i = 0; i < n; i++) {
        ggml_backend_dev_t dev = ggml_backend_dev_get(i);
        printf("device %zu: %s (%s)\n", i, ggml_backend_dev_name(dev), ggml_backend_dev_description(dev));
        if (ggml_backend_dev_type(dev) == GGML_BACKEND_DEVICE_TYPE_CPU) cpu = 1;
    }
    for (size_t i = 0; i < ggml_backend_reg_count(); i++)
        printf("backend %zu: %s\n", i, ggml_backend_reg_name(ggml_backend_reg_get(i)));
    if (!cpu) {
        fprintf(stderr, "backend-check: no CPU backend loaded\n");
        return 1;
    }
    return 0;
}
