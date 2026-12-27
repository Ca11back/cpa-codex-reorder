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
		if id != "" && !seen[id] && !reorder.IsAPIKeyID(id) {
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
	probe := batchProbe{base: base, url: cfg.QuotaProbeURL, headers: headers}
	for i, item := range items {
		select {
		case <-stop:
			return
		default:
		}
		batchSetResult(i, batchChecking, "")
		status, detail := openBatchAccount(stop, item.AuthID, i, &probe, func() {
			batchSetResult(i, batchOpening, "")
		})
		batchSetResult(i, status, detail)
		if probe.stopReason != "" {
			for j := i + 1; j < len(items); j++ {
				batchSetResult(j, batchSkipped, "批量开窗已停止："+probe.stopReason)
			}
			return
		}
	}
	// Let callbacks and the reset countdown advance while processing the rest
	// of the batch. A follow-up can only query quota, never send another prompt.
	for _, v := range probe.pending {
		status, detail := verifyBatchAccount(stop, v, &probe)
		batchSetResult(v.position, status, detail)
		if probe.stopReason != "" {
			return
		}
	}
}

type batchVerification struct {
	position      int
	id, authIndex string
	due           time.Time
}

func availableBatchAccount(id string) (pluginapi.HostAuthFileEntry, bool, error) {
	entries, _, offered, err := hostAccounts()
	entry := entries[id]
	available := entry.AuthIndex != "" &&
		slices.ContainsFunc(offered, func(candidate reorder.Candidate) bool { return candidate.ID == id })
	return entry, available, err
}

func openBatchAccount(stop chan struct{}, id string, position int, probe *batchProbe, opening func()) (string, string) {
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
	caller, err := authorizeWarmup(probe.base, cfg.WarmupAPIKeyFile, cfg.Warmup.Model)
	engine.RecordAccess(cfg, err)
	if err != nil {
		return batchSkipped, err.Error()
	}
	usage, observedAt, err := probe.check(entry.AuthIndex)
	if err != nil {
		if probe.stopReason == "" && probe.failures == 0 {
			engine.RecordProbeError(id, err.Error())
		}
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
	if engine.WarmupQuotaReady(id) {
		return batchOpened, ""
	}
	probe.pending = append(probe.pending, batchVerification{position, id, entry.AuthIndex, time.Now().Add(usage.RecheckAfter)})
	return batchSent, ""
}

func verifyBatchAccount(stop chan struct{}, v batchVerification, probe *batchProbe) (string, string) {
	for !engine.WarmupQuotaReady(v.id) {
		wait := time.Until(v.due)
		if wait <= 0 {
			break
		}
		select {
		case <-stop:
			return batchSent, "插件停止，未复查开窗结果"
		case <-time.After(min(wait, 250*time.Millisecond)):
		}
	}
	if engine.WarmupQuotaReady(v.id) {
		return batchOpened, ""
	}
	select {
	case <-stop:
		return batchSent, "插件停止，未复查开窗结果"
	default:
	}
	entry, available, err := availableBatchAccount(v.id)
	if err != nil || !available || entry.AuthIndex != v.authIndex {
		return batchSent, "账号已变更或不可用，未复查开窗结果"
	}
	usage, observedAt, err := probe.check(v.authIndex)
	if err != nil {
		return batchSent, "开窗结果未确认：" + err.Error()
	}
	view := engine.ApplyProbe(v.id, usage, observedAt)
	if view.WeeklyState != reorder.WeeklyOpen {
		return batchSent, "额度查询未确认周窗口开启"
	}
	return batchOpened, ""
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

// One batch shares the same management route, including checks after a send.
// Only an upstream response or a recognized credential failure belongs to an account.
type batchProbe struct {
	pending    []batchVerification
	base, url  string
	headers    http.Header
	failures   int
	stopReason string
}

func (p *batchProbe) sharedFailure(reason string, transient bool) error {
	p.failures++
	if !transient {
		p.stopReason = reason
	} else if p.failures >= 3 {
		p.stopReason = "连续 3 次无法完成额度查询，最近一次：" + reason
	}
	return errors.New(reason)
}

func (p *batchProbe) check(authIndex string) (reorder.ProbeResult, time.Time, error) {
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
	}{authIndex, http.MethodGet, p.url, upstreamHeaders})
	if err != nil {
		return empty, time.Time{}, p.sharedFailure("无法构造 CPA 额度查询请求", false)
	}
	req, err := http.NewRequest(http.MethodPost, p.base+"/v8/management/requests/api-call", bytes.NewReader(body))
	if err != nil {
		return empty, time.Time{}, p.sharedFailure("无法构造 CPA 额度查询请求", false)
	}
	req.Header = p.headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	observedAt := time.Now()
	resp, err := warmupLoopbackClient.Do(req)
	if err != nil {
		return empty, time.Time{}, p.sharedFailure("无法连接本机 CPA 额度查询接口", true)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusBadRequest {
			var out struct {
				Error string `json:"error"`
			}
			if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&out) == nil {
				switch out.Error {
				case "auth credential not found for auth_index", "auth token not found", "auth token refresh failed":
					p.failures = 0
					return empty, time.Time{}, errors.New("CPA 无法取得该账号的访问令牌")
				}
			}
		}
		reason := fmt.Sprintf("CPA api-call HTTP %d", resp.StatusCode)
		switch resp.StatusCode {
		case 401, 403:
			reason += "，请检查管理密钥和访问权限"
		case 404, 405:
			reason += "，请检查本机 CPA v8 管理接口"
		}
		return empty, time.Time{}, p.sharedFailure(reason, resp.StatusCode >= 500)
	}
	var out struct {
		StatusCode int     `json:"status_code"`
		Body       *string `json:"body"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*probeMaxBodyBytes+1))
	if err != nil {
		return empty, time.Time{}, p.sharedFailure("读取 CPA 额度查询响应失败", true)
	}
	if len(raw) > 4*probeMaxBodyBytes || json.Unmarshal(raw, &out) != nil || out.StatusCode < 100 || out.StatusCode > 599 || out.Body == nil || len(*out.Body) > probeMaxBodyBytes {
		return empty, time.Time{}, p.sharedFailure("CPA 返回了无效的额度查询结果", false)
	}
	p.failures = 0
	if out.StatusCode != http.StatusOK {
		return empty, time.Time{}, fmt.Errorf("额度接口 HTTP %d", out.StatusCode)
	}
	result, err := reorder.ParseUsageResponse([]byte(*out.Body), observedAt)
	return result, observedAt, err
}
