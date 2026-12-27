package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ca11back/cpa-codex-reorder/internal/reorder"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestBatchWarmupRechecksBeforeSending(t *testing.T) {
	const id = "test.json"
	const idle = `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":604800}}}`
	const open = `{"rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":604800,"reset_after_seconds":300000}}}`
	const missing = `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_after_seconds":18000}}}`
	for _, tc := range []struct {
		name, usage, result string
		code, sends, checks int
		trafficDuringCheck  bool
	}{
		{name: "opened upstream after preview", usage: open, code: 200, result: batchSkipped, checks: 1},
		{name: "sticky request dispatched during quota check", usage: idle, code: 200, result: batchSkipped, checks: 1, trafficDuringCheck: true},
		{name: "quota query failed", code: 429, result: batchSkipped, checks: 1},
		{name: "weekly window missing", usage: missing, code: 200, result: batchSkipped, checks: 1},
		{name: "confirmed still idle", usage: idle, code: 200, result: batchOpened, sends: 1, checks: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetPlugin(t, []pluginapi.HostAuthFileEntry{{ID: id, AuthIndex: "idx", Provider: "codex"}})
			request := reorder.PickInput{SessionID: "session", Scope: "client", Candidates: []reorder.Candidate{{ID: id}}}
			if tc.trafficDuringCheck {
				engine.Pick(request)
			}
			observed := time.Now()
			state, err := reorder.ParseUsageResponse([]byte(idle), observed)
			if err != nil {
				t.Fatal(err)
			}
			engine.ApplyProbe(id, state, observed)
			baseHostCall := hostCall
			sends := 0
			hostCall = func(method string, payload any) (json.RawMessage, error) {
				if method == pluginabi.MethodHostModelExecute {
					sends++
					if payload.(pluginapi.HostModelExecutionRequest).AuthID != id {
						t.Fatal("warmup request was not pinned to its target")
					}
					return json.RawMessage(`{"status_code":200}`), nil
				}
				return baseHostCall(method, payload)
			}
			var checks atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v8/management/requests/api-call" || r.Header.Get("X-Management-Key") != "test-only" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if tc.trafficDuringCheck {
					engine.Pick(request)
				}
				body := tc.usage
				if checks.Add(1) > 1 {
					body = open
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status_code": tc.code, "body": body})
			}))
			defer server.Close()
			probe := &batchProbe{base: server.URL, url: "https://example.invalid/usage", headers: http.Header{"X-Management-Key": {"test-only"}}}
			status, detail := openBatchAccount(make(chan struct{}), id, 0, probe, func() {})
			if status == batchSent {
				v := probe.pending[0]
				if time.Until(v.due) < 4*time.Second || checks.Load() != 1 {
					t.Fatal("post-send check must wait beyond the idle tolerance")
				}
				stop := make(chan struct{})
				close(stop)
				if got, _ := verifyBatchAccount(stop, v, probe); got != batchSent || checks.Load() != 1 {
					t.Fatal("cancelled verification made a request")
				}
				v.due = time.Now()
				status, detail = verifyBatchAccount(make(chan struct{}), v, probe)
			}
			if status != tc.result || sends != tc.sends || int(checks.Load()) != tc.checks {
				t.Fatalf("got %s (%s), %d model requests, %d quota checks", status, detail, sends, checks.Load())
			}
			if tc.sends != 0 {
				status, detail := openBatchAccount(make(chan struct{}), id, 0, probe, func() {})
				if status != batchSkipped || sends != tc.sends {
					t.Fatalf("repeat opening got %s (%s), %d model requests", status, detail, sends)
				}
			}
		})
	}
}

// Only an account-level error may change its last probe result. A management
// failure must never send an opening request, even when the old quota is idle.
func TestBatchProbeFailureScope(t *testing.T) {
	const upstream401 = `{"status_code":401,"body":"expired"}`
	const authMissing = `{"error":"auth token not found"}`
	for _, tc := range []struct {
		name          string
		codes         []int
		body          string
		checks        int
		accountErrors []int
	}{
		{"management key rotated", []int{401}, "", 1, nil},
		{"forbidden", []int{403}, "", 1, nil},
		{"missing route", []int{404}, "404 page not found", 1, nil},
		{"wrong method", []int{405}, "", 1, nil},
		{"manager rate limit", []int{429}, "", 1, nil},
		{"HTML response", []int{200}, "<html>", 1, nil},
		{"missing status", []int{200}, `{"body":""}`, 1, nil},
		{"shared request invalid", []int{400}, `{"error":"invalid url"}`, 1, nil},
		{"missing credential", []int{400}, authMissing, 5, []int{0, 1, 2, 3, 4}},
		{"upstream unauthorized", []int{200}, upstream401, 5, []int{0, 1, 2, 3, 4}},
		{"repeated gateway failures", []int{502, 503, 502}, "", 3, nil},
		{"valid upstream response resets streak", []int{502, 502, 200, 502, 502}, upstream401, 5, []int{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var entries []pluginapi.HostAuthFileEntry
			var items []warmupBatchItem
			for _, id := range []string{"a.json", "b.json", "c.json", "d.json", "e.json"} {
				entries = append(entries, pluginapi.HostAuthFileEntry{ID: id, AuthIndex: "index-" + id, Provider: "codex"})
				items = append(items, warmupBatchItem{AuthID: id, Status: batchQueued})
			}
			resetPlugin(t, entries)
			for _, item := range items {
				engine.ApplyProbe(item.AuthID, reorder.ProbeResult{WeeklyIdle: true}, time.Now())
			}
			original := hostCall
			hostCall = func(method string, payload any) (json.RawMessage, error) {
				if method == pluginabi.MethodHostModelExecute {
					t.Fatal("sent model request after failed quota check")
				}
				return original(method, payload)
			}
			var checks atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v0/resource/plugins/codex-reorder/dashboard" {
					w.Header().Set(warmupLoopbackHeader, warmupInstance)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				n := int(checks.Add(1)) - 1
				w.WriteHeader(tc.codes[n%len(tc.codes)])
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			cfg := engine.Config()
			cfg.WarmupManagementPort = srv.Listener.Addr().(*net.TCPAddr).Port
			engine.SetConfig(cfg)
			oldBatch, oldHeaders := lastBatch, batchHeaders
			defer func() { lastBatch, batchHeaders = oldBatch, oldHeaders }()
			lastBatch = &warmupBatchView{Running: true, Items: items}
			batchHeaders = http.Header{"X-Management-Key": {"test"}}
			runWarmupBatch(make(chan struct{}))
			if int(checks.Load()) != tc.checks || lastBatch.Running {
				t.Fatalf("got %d checks, want %d: %+v", checks.Load(), tc.checks, lastBatch)
			}
			for i, item := range lastBatch.Items {
				if item.Status != batchSkipped || (i >= tc.checks && !strings.Contains(item.Detail, "批量开窗已停止")) {
					t.Fatalf("item %d: %+v", i, item)
				}
				info := engine.ProbeInfo(item.AuthID)
				if (info.LastProbeError != "") != slices.Contains(tc.accountErrors, i) {
					t.Errorf("account %d error: %q", i, info.LastProbeError)
				}
			}
		})
	}
}
