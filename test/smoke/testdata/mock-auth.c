// Smoke-only CPA auth provider. Ordinary Codex JSON files cannot override
// base_url, so attach a loopback endpoint to three synthetic file accounts.
#include "../../../abi.h"
#include <stdio.h>
#include <string.h>

static int call(char *method, uint8_t *body, size_t len, cliproxy_buffer *out) {
    const char *reply = "{\"ok\":true,\"result\":{}}";
    char parsed[512];
    if (!strcmp(method, "plugin.register") || !strcmp(method, "plugin.reconfigure")) {
        reply = "{\"ok\":true,\"result\":{\"schema_version\":1,"
                "\"metadata\":{\"Name\":\"mock-auth\",\"Version\":\"0.1.0\",\"Author\":\"smoke\","
                "\"GitHubRepository\":\"https://github.com/Ca11back/cpa-codex-reorder\"},"
                "\"capabilities\":{\"auth_provider\":true}}}";
    } else if (!strcmp(method, "auth.identifier")) {
        reply = "{\"ok\":true,\"result\":{\"identifier\":\"codex\"}}";
    } else if (!strcmp(method, "auth.parse")) {
        char *request = calloc(len + 1, 1);
        if (!request)
            return 1;
        memcpy(request, body, len);
        char id = strstr(request, "k-a.json")   ? 'a'
                  : strstr(request, "k-b.json") ? 'b'
                  : strstr(request, "k-c.json") ? 'c'
                                                : 0;
        free(request);
        if (id) {
            snprintf(parsed, sizeof(parsed),
                     "{\"ok\":true,\"result\":{\"Handled\":true,\"Auth\":{"
                     "\"Provider\":\"codex\",\"ID\":\"k-%c.json\",\"FileName\":\"k-%c.json\","
                     "\"Attributes\":{\"base_url\":\"http://127.0.0.1:%d\"},"
                     "\"Metadata\":{\"type\":\"codex\",\"access_token\":\"k-%c\","
                     "\"email\":\"k-%c@example.com\",\"plan_type\":\"team\",\"prefix\":\"%s\"}}}}",
                     id, id, MOCK_PORT, id, id, id == 'c' ? "pc" : "");
            reply = parsed;
        }
    }
    out->len = strlen(reply);
    out->ptr = malloc(out->len);
    if (!out->ptr)
        return 1;
    memcpy(out->ptr, reply, out->len);
    return 0;
}

static void release(void *ptr, size_t len) {
    (void)len;
    free(ptr);
}
static void shutdown_plugin(void) {}

#ifdef _WIN32
__declspec(dllexport)
#endif
int cliproxy_plugin_init(cliproxy_host_api *host, cliproxy_plugin_api *plugin) {
    (void)host;
    *plugin = (cliproxy_plugin_api){1, call, release, shutdown_plugin};
    return 0;
}
