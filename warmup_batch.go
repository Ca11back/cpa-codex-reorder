package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ca11back/cpa-codex-reorder/internal/reorder"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	warmupBatchPath = "/codex-reorder/warmup-batch"
	batchQueued     = "queued"
	batchChecking   = "checking"
	batchOpening    = "opening"
	batchSent       = "sent"
	batchOpened     = "opened"
	batchSkipped    = "skipped"
	batchFailed     = "failed"
)

var (
	batchMu         sync.Mutex
	lastBatch       *warmupBatchView
	batchHeaders    http.Header
	warmupBatchWake = make(chan struct{}, 1)
)

type warmupBatchItem struct {
	AuthID string `json:"auth_id"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type warmupBatchView struct {
	Running bool              `json:"running"`
	Items   []warmupBatchItem `json:"items"`
}

func batchSnapshot() *warmupBatchView {
	batchMu.Lock()
	defer batchMu.Unlock()
	if lastBatch == nil {
		return nil
	}
	return &warmupBatchView{Running: lastBatch.Running, Items: slices.Clone(lastBatch.Items)}
}

func queueWarmupBatch(raw []byte, headers http.Header) (int, map[string]any) {
	var req struct {
		AuthIDs []string `json:"auth_ids"`
	}
	if len(raw) > probeMaxBodyBytes || json.Unmarshal(raw, &req) != nil || len(req.AuthIDs) == 0 {
		return http.StatusBadRequest, map[string]any{"error": "需要提供要开窗的账号"}
	}
	keys := make(http.Header)
	for _, name := range []string{"Authorization", "X-Management-Key"} {
		if value := headers.Get(name); value != "" {
			keys.Set(name, value)
		}
	}
	if len(keys) == 0 {
		return http.StatusBadRequest, map[string]any{"error": "缺少用于额度复查的管理密钥"}
	}
	items := make([]warmupBatchItem, 0, len(req.AuthIDs))
	seen := make(map[string]bool, len(req.AuthIDs))
	for _, id := range req.AuthIDs {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			items = append(items, warmupBatchItem{AuthID: id, Status: batchQueued})
		}
	}
	if len(items) == 0 {
		return http.StatusBadRequest, map[string]any{"error": "需要提供要开窗的账号"}
	}
	saverMu.Lock()
	defer saverMu.Unlock()
	if saverStop == nil {
		return http.StatusServiceUnavailable, map[string]any{"error": "开窗服务正在重载"}
	}
	batchMu.Lock()
	defer batchMu.Unlock()
	if lastBatch != nil && lastBatch.Running {
		return http.StatusConflict, map[string]any{"error": "已有批量开窗任务在运行"}
	}
	lastBatch = &warmupBatchView{Running: true, Items: items}
	batchHeaders = keys
	select {
	case warmupBatchWake <- struct{}{}:
	default:
	}
	return http.StatusAccepted, map[string]any{"queued": len(items)}
}

func batchSetResult(index int, status, detail string) {
	batchMu.Lock()
	defer batchMu.Unlock()
	lastBatch.Items[index].Status, lastBatch.Items[index].Detail = status, detail
}

func finishWarmupBatch() {
	batchMu.Lock()
	defer batchMu.Unlock()
	finishWarmupBatchLocked()
}

func discardQueuedWarmupBatch() {
	batchMu.Lock()
	defer batchMu.Unlock()
	if batchHeaders != nil {
		finishWarmupBatchLocked()
	}
}

func finishWarmupBatchLocked() {
	batchHeaders = nil
	if lastBatch != nil && lastBatch.Running {
		for i := range lastBatch.Items {
			if lastBatch.Items[i].Status == batchQueued {
				lastBatch.Items[i].Status = batchSkipped
				lastBatch.Items[i].Detail = "插件停止运行"
			}
		}
		lastBatch.Running = false
	}
}

// runWarmupBatch runs on the same worker as single-account and automatic jobs.
func runWarmupBatch(stop chan struct{}) {
	batchMu.Lock()
	headers := batchHeaders
	if headers == nil {
		batchMu.Unlock()
		return
	}
	batchHeaders = nil
	items := slices.Clone(lastBatch.Items)
	batchMu.Unlock()
	defer finishWarmupBatch()

	cfg := engine.Config()
	base := warmupLoopbackURL(cfg.WarmupManagementPort)
	if err := checkWarmupLoopback(base); err != nil {
		engine.RecordAccess(cfg, err)
		for i := range items {
			batchSetResult(i, batchSkipped, err.Error())
		}
		return
	}
	for i, item := range items {
		select {
		case <-stop:
			return
		default:
		}
		batchSetResult(i, batchChecking, "")
		status, detail := openBatchAccount(stop, item.AuthID, base, cfg.QuotaProbeURL, headers, func() {
			batchSetResult(i, batchOpening, "")
		})
		batchSetResult(i, status, detail)
	}
}

func availableBatchAccount(id string) (pluginapi.HostAuthFileEntry, bool, error) {
	entries, _, offered, err := hostAccounts()
	entry := entries[id]
	available := entry.AuthIndex != "" && !strings.Contains(strings.ToLower(id), ":apikey:") &&
		slices.ContainsFunc(offered, func(candidate reorder.Candidate) bool { return candidate.ID == id })
	return entry, available, err
}

func openBatchAccount(stop chan struct{}, id, base, quotaURL string, headers http.Header, opening func()) (string, string) {
	entry, available, err := availableBatchAccount(id)
	if err != nil {
		return batchSkipped, "无法读取 CPA 账号状态"
	}
	if !available {
		return batchSkipped, "账号当前不可用"
	}
	if err := engine.CheckBatchWarmup(id); err != nil {
		return batchSkipped, batchSkipReason(err)
	}
	cfg := engine.Config()
	if why := engine.AccessBlocked(); why != "" {
		return batchSkipped, why
	}
	caller, err := authorizeWarmup(base, cfg.WarmupAPIKeyFile, cfg.Warmup.Model)
	engine.RecordAccess(cfg, err)
	if err != nil {
		return batchSkipped, err.Error()
	}
	usage, observedAt, err := probeBatchAccount(base, quotaURL, entry.AuthIndex, headers)
	if err != nil {
		engine.RecordProbeError(id, err.Error())
		return batchSkipped, "执行前额度复查失败：" + err.Error()
	}
	view := engine.ApplyProbe(id, usage, observedAt)
	if view.WeeklyState == reorder.WeeklyOpen || view.WeeklyState == reorder.WeeklyProvisional {
		return batchSkipped, "周窗口已在计时或已有请求在开窗"
	}
	if usage.Weekly == nil || !usage.WeeklyIdle {
		return batchSkipped, "额度查询未确认周窗口未开"
	}
	current, available, err := availableBatchAccount(id)
	if err != nil || !available || current.AuthIndex != entry.AuthIndex {
		return batchSkipped, "账号在复查后已不可用或已变更"
	}
	select {
	case <-stop:
		return batchSkipped, "插件停止运行"
	default:
	}
	job, err := engine.StartVerifiedWarmup(id, observedAt)
	if err != nil {
		return batchSkipped, batchSkipReason(err)
	}
	opening()
	status, message := executeOpening(stop, job, cfg, caller)
	if status < 200 || status >= 300 || message != "" {
		return batchFailed, message
	}
	if engine.WeeklyWindowOpen(id) {
		return batchOpened, ""
	}
	select {
	case <-stop:
		return batchSent, "请求已发送，插件停止后未复查开窗结果"
	default:
	}
	usage, observedAt, err = probeBatchAccount(base, quotaURL, entry.AuthIndex, headers)
	if err != nil {
		return batchSent, "请求已发送，开窗结果未确认：" + err.Error()
	}
	view = engine.ApplyProbe(id, usage, observedAt)
	if view.WeeklyState == reorder.WeeklyOpen {
		return batchOpened, ""
	}
	return batchSent, "请求已发送，额度查询未确认周窗口开启"
}

func batchSkipReason(err error) string {
	switch {
	case errors.Is(err, reorder.ErrDraining):
		return err.Error()
	case errors.Is(err, reorder.ErrWindowRunning):
		return "周窗口已在计时或已有请求在开窗"
	case errors.Is(err, reorder.ErrWarmupBusy):
		return "已有开窗任务在排队、执行或等待确认"
	case errors.Is(err, reorder.ErrWarmupExhausted):
		return "额度已用尽"
	default:
		return "额度查询未确认周窗口未开"
	}
}

func probeBatchAccount(base, quotaURL, authIndex string, headers http.Header) (reorder.ProbeResult, time.Time, error) {
	var empty reorder.ProbeResult
	upstreamHeaders := map[string]string{"Authorization": "Bearer $TOKEN$", "Content-Type": "application/json", "User-Agent": probeUserAgent, "Cache-Control": "no-cache"}
	if accountID := accountIDOf(authIndex); accountID != "" {
		upstreamHeaders["Chatgpt-Account-Id"] = accountID
	}
	body, err := json.Marshal(struct {
		AuthIndex string            `json:"auth_index"`
		Method    string            `json:"method"`
		URL       string            `json:"url"`
		Header    map[string]string `json:"header"`
	}{authIndex, http.MethodGet, quotaURL, upstreamHeaders})
	if err != nil {
		return empty, time.Time{}, err
	}
	req, err := http.NewRequest(http.MethodPost, base+"/v8/management/requests/api-call", bytes.NewReader(body))
	if err != nil {
		return empty, time.Time{}, err
	}
	req.Header = headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	observedAt := time.Now()
	resp, err := warmupLoopbackClient.Do(req)
	if err != nil {
		return empty, time.Time{}, errors.New("无法连接本机 CPA 额度查询接口")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return empty, time.Time{}, fmt.Errorf("CPA api-call HTTP %d", resp.StatusCode)
	}
	var out struct {
		StatusCode int    `json:"status_code"`
		Body       string `json:"body"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*probeMaxBodyBytes)).Decode(&out); err != nil || len(out.Body) > probeMaxBodyBytes {
		return empty, time.Time{}, errors.New("CPA 返回了无效的额度查询结果")
	}
	if out.StatusCode != http.StatusOK {
		return empty, time.Time{}, fmt.Errorf("额度接口 HTTP %d", out.StatusCode)
	}
	result, err := reorder.ParseUsageResponse([]byte(out.Body), observedAt)
	return result, observedAt, err
}
