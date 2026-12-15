package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Ca11back/cpa-codex-reorder/internal/reorder"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Automatic weekly window opening. The engine decides which account to open
// when; this worker sends the request through CPA (host.model.execute pinned to
// the account, so CPA uses the account's own token, proxy and client
// cloaking) and reports the outcome back.

const (
	warmupPath = "/codex-reorder/warmup"
	// warmupFirstCheck is the delay of the first check after the workers start.
	warmupFirstCheck = 15 * time.Second
	// apiKeyCandidateWindow: with manage_api_keys, config API keys CPA offered
	// within this window can be opened too (they are not in host.auth.list).
	apiKeyCandidateWindow = 24 * time.Hour
)

var warmupWake = make(chan struct{}, 1)

// wakeWarmup makes the worker check now (manual requests).
func wakeWarmup() {
	select {
	case warmupWake <- struct{}{}:
	default:
	}
}

func warmupLoop(stop chan struct{}) {
	timer := time.NewTimer(warmupFirstCheck)
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-warmupBatchWake:
			runWarmupBatch(stop)
			continue
		case <-warmupWake:
		case <-timer.C:
		}
		runWarmup(stop)
		timer.Reset(engine.Config().Warmup.CheckInterval)
	}
}

// Preflight errors are global, not model attempts. Keep the original
// due date and release the claim instead of spending an account's budget.
func checkAccess(cfg reorder.Config) (warmupCaller, error) {
	caller, err := authorizeWarmup(warmupLoopbackURL(cfg.WarmupManagementPort), cfg.WarmupAPIKeyFile, cfg.Warmup.Model)
	engine.RecordAccess(cfg, err)
	return caller, err
}

func runWarmup(stop chan struct{}) {
	if !engine.WarmupWanted() {
		return
	}
	job := engine.WarmupTick(warmupAllowed())
	if job == nil {
		return
	}
	cfg := engine.Config()
	caller, err := checkAccess(cfg)
	if err != nil {
		engine.ReadyWarmup(job, true)
		return
	}
	executeOpening(stop, job, cfg, caller)
}

// executeOpening is the single dispatch point for manual and automatic work.
func executeOpening(stop chan struct{}, job *reorder.WarmupJob, cfg reorder.Config, caller warmupCaller) (int, string) {
	current := engine.Config()
	cancel := current.WarmupAPIKeyFile != cfg.WarmupAPIKeyFile || current.WarmupManagementPort != cfg.WarmupManagementPort || current.Warmup.Model != cfg.Warmup.Model
	select {
	case <-stop:
		cancel = true
	default:
	}
	if !engine.ReadyWarmup(job, cancel) {
		return 0, "状态或配置已变化，未发送"
	}
	status, message := sendWarmup(job, caller)
	engine.FinishWarmup(job, status, message)
	return status, message
}

// warmupAllowed lists the accounts CPA would currently use: Codex account
// credentials that are enabled, available and not cooling down; with
// manage_api_keys also the config API keys CPA offered recently.
func warmupAllowed() map[string]bool {
	entries, _, _, err := hostAccounts()
	if err != nil {
		return nil
	}
	now := time.Now()
	allowed := make(map[string]bool, len(entries))
	for id, entry := range entries {
		if strings.Contains(strings.ToLower(id), ":apikey:") {
			continue
		}
		if entry.Disabled || entry.Unavailable || strings.EqualFold(entry.Status, "disabled") || entry.NextRetryAfter.After(now) {
			continue
		}
		allowed[id] = true
	}
	if engine.Config().ManageAPIKeys {
		for _, id := range engine.RecentCandidates(apiKeyCandidateWindow) {
			if strings.Contains(strings.ToLower(id), ":apikey:") {
				allowed[id] = true
			}
		}
	}
	return allowed
}

// warmupBody is a minimal OpenAI Responses request.
func warmupBody(job *reorder.WarmupJob) ([]byte, error) {
	body := map[string]any{"model": job.Model, "input": job.Prompt, "stream": false, "store": false}
	if job.ReasoningEffort != "" {
		body["reasoning"] = map[string]any{"effort": job.ReasoningEffort}
	}
	return json.Marshal(body)
}

// sendWarmup runs the request through CPA pinned to the account. It returns the
// HTTP status and an error text (empty on success).
func sendWarmup(job *reorder.WarmupJob, caller warmupCaller) (int, string) {
	if caller.scope != "" && caller.model != job.Model {
		return 0, "开窗模型在权限校验后已变更，请重新发起开窗"
	}
	body, err := warmupBody(job)
	if err != nil {
		return 0, err.Error()
	}
	raw, err := hostCall(pluginabi.MethodHostModelExecute, pluginapi.HostModelExecutionRequest{
		EntryProtocol: "openai-response",
		Model:         job.Model,
		Body:          body,
		Headers:       http.Header{warmupJobHeader: {job.JobToken}},
		AuthID:        job.AuthID,
		Path:          "/v1/responses",
		CallerScope:   caller.scope,
	})
	if err != nil {
		if caller.scope == "" && strings.HasSuffix(err.Error(), "model execution failed with status 403") {
			return http.StatusForbidden, "开窗请求返回 403。若已启用模型权限规则，请配置 warmup_api_key_file"
		}
		return 0, err.Error()
	}
	var resp pluginapi.HostModelExecutionResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, "decode model execution response: " + err.Error()
	}
	if resp.StatusCode == 0 {
		resp.StatusCode = http.StatusOK
	}
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(strings.Join(strings.Fields(string(resp.Body)), " "), 160))
	}
	return resp.StatusCode, ""
}

type warmupRequest struct {
	AuthID string `json:"auth_id"`
}

// The single-account endpoint is an adapter, not a second execution path.
func queueWarmup(raw []byte, headers http.Header) (int, map[string]any) {
	var req warmupRequest
	if json.Unmarshal(raw, &req) != nil || strings.TrimSpace(req.AuthID) == "" {
		return 400, map[string]any{"error": "auth_id is required"}
	}
	id := strings.TrimSpace(req.AuthID)
	if _, ok, err := availableBatchAccount(id); err != nil || !ok {
		return 400, map[string]any{"error": "账号当前不可用"}
	}
	if err := engine.CheckBatchWarmup(id); err != nil {
		return 409, map[string]any{"error": batchSkipReason(err)}
	}
	body, _ := json.Marshal(map[string][]string{"auth_ids": {id}})
	return queueWarmupBatch(body, headers)
}
