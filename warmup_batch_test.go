package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
			status, detail := openBatchAccount(make(chan struct{}), id, server.URL, "https://example.invalid/usage", http.Header{"X-Management-Key": {"test-only"}}, func() {})
			if status != tc.result || sends != tc.sends || int(checks.Load()) != tc.checks {
				t.Fatalf("got %s (%s), %d model requests, %d quota checks", status, detail, sends, checks.Load())
			}
			if tc.sends != 0 {
				status, detail := openBatchAccount(make(chan struct{}), id, server.URL, "https://example.invalid/usage", nil, func() {})
				if status != batchSkipped || sends != tc.sends {
					t.Fatalf("repeat opening got %s (%s), %d model requests", status, detail, sends)
				}
			}
		})
	}
}
