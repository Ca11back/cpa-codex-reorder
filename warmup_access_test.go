package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWarmupChecksDedicatedKeyAndModel(t *testing.T) {
	const key = "test-warmup-key"
	const model = "gpt-6-luna"
	keyFile := filepath.Join(t.TempDir(), "warmup.key")
	if err := os.WriteFile(keyFile, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, catalog string
		status        int
		wrongInstance bool
		wantError     string
	}{
		{name: "authorized", status: 200, catalog: `{"data":[{"id":"gpt-6-luna"}]}`},
		{name: "revoked", status: 401, wantError: "HTTP 401"},
		{name: "empty policy result", status: 200, catalog: `{"data":[]}`, wantError: "未获授权"},
		{name: "key has broader access", status: 200, catalog: `{"data":[{"id":"gpt-6-luna"},{"id":"another-model"}]}`, wantError: "应仅包含"},
		{name: "different loopback service", wrongInstance: true, wantError: "无法核对"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var modelChecks atomic.Int32
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/models" {
					modelChecks.Add(1)
					if r.Header.Get("Authorization") != "Bearer "+key {
						t.Error("model check did not use the dedicated key")
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.catalog)
					return
				}
				if r.Header.Get("Authorization") != "" {
					t.Error("loopback identity check received a credential")
				}
				if !tc.wrongInstance {
					w.Header().Set(warmupLoopbackHeader, warmupInstance)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer local.Close()
			caller, err := authorizeWarmup(local.URL, keyFile, model)
			if tc.wantError == "" {
				want := fmt.Sprintf("%x", sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00"+key)))
				if err != nil || caller.scope != want || caller.model != model || modelChecks.Load() != 1 {
					t.Fatalf("authorized caller = %+v, checks = %d, err = %v", caller, modelChecks.Load(), err)
				}
				return
			}
			if err == nil || caller.scope != "" || !strings.Contains(err.Error(), tc.wantError) || strings.Contains(err.Error(), key) {
				t.Fatalf("invalid caller = %+v, err = %v", caller, err)
			}
			if tc.wrongInstance && modelChecks.Load() != 0 {
				t.Fatal("sent a dedicated key to a different loopback service")
			}
		})
	}
}
