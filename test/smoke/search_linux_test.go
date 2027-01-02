package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Unlike Responses, standalone search uses a fixed ChatGPT URL for OAuth.
// Exercise the real host's selection contract without any upstream access.
func TestStandaloneSearchHost(t *testing.T) {
	bin, lib := os.Getenv("CPA_BIN"), os.Getenv("REORDER_LIB")
	if bin == "" || lib == "" {
		t.Skip("requires CPA_BIN and REORDER_LIB in an isolated network namespace")
	}
	ifaces, err := net.Interfaces()
	if err != nil || len(ifaces) != 1 || ifaces[0].Flags&net.FlagLoopback == 0 {
		t.Fatal("run inside unshare -rn with only loopback enabled")
	}
	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect && r.Host == "chatgpt.com:443" {
			connects.Add(1)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	dir := t.TempDir()
	port := freePort()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	write := func(name string, data []byte) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	so, err := os.ReadFile(lib)
	if err != nil {
		t.Fatal(err)
	}
	write("plugins/codex-reorder.so", so)
	for _, id := range []string{"a", "b"} {
		write("auths/"+id+".json", []byte(fmt.Sprintf(`{"type":"codex","email":"%s@example.invalid","plan_type":"team","access_token":"synthetic-%s","proxy_url":%q}`, id, id, proxy.URL)))
	}
	write("config.yaml", []byte(fmt.Sprintf(`config-version: 8
server: {host: 127.0.0.1, port: %d, kv-store: {disabled: true}}
management: {secret-key: %q, disable-control-panel: true}
access: {api-keys: [%q, smoke-other]}
oauth: {auth-dir: %q}
routing: {strategy: round-robin, session-affinity: true}
plugins:
  enabled: true
  dir: %q
  configs:
    codex-reorder: {enabled: true, warmup_enabled: false}
`, port, mgmtKey, clientKey, filepath.Join(dir, "auths"), filepath.Join(dir, "plugins"))))
	startCPA(bin, dir)
	defer stopCurrent()
	deadline := time.Now().Add(20 * time.Second)
	for {
		r, _ := http.NewRequest(http.MethodGet, base+"/v1/models", nil)
		r.Header.Set("Authorization", "Bearer "+clientKey)
		if resp, err := http.DefaultClient.Do(r); err == nil {
			models, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && bytes.Contains(models, []byte(`"`+model+`"`)) && len(state(base).Accounts) == 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("search fixture not ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	for i, key := range []string{clientKey, clientKey, "smoke-other"} {
		path := "/v1/alpha/search"
		if i == 1 {
			path = "/backend-api/codex/alpha/search"
		}
		code, _ := do("POST", base+path, key, `{"model":"`+model+`","id":"search-session","commands":{"search_query":[{"q":"mock"}]}}`)
		if code != 502 {
			t.Fatalf("expected local proxy rejection, got %d", code)
		}
	}
	var result struct {
		stateDoc
		Activity struct {
			Picks map[string]int `json:"picks"`
		} `json:"activity"`
	}
	if err := json.Unmarshal([]byte(get(base+"/v0/management/codex-reorder/state", mgmtKey)), &result); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"search": 2, "search_sticky": 1}
	if os.Getenv("SEARCH_NO_SCOPE") == "1" {
		want = map[string]int{"search": 3}
	}
	if !maps.Equal(result.Activity.Picks, want) || len(result.Sessions) != 0 || connects.Load() != 3 {
		t.Fatalf("picks=%v sessions=%d proxy connections=%d", result.Activity.Picks, len(result.Sessions), connects.Load())
	}
	for _, a := range result.Accounts {
		if a.WeeklyState == "provisional" {
			t.Fatal("search started a provisional window")
		}
	}
}
