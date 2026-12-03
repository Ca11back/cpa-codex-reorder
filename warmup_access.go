package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	warmupJobHeader      = "X-Codex-Reorder-Warmup-Job"
	warmupLoopbackHeader = "X-Codex-Reorder-Instance"
	warmupMaxKeyBytes    = 4096
)

var (
	warmupInstance = rand.Text()
	// Keys go only to this CPA's loopback listener. Never follow redirects or
	// inherit a proxy from the environment.
	warmupLoopbackClient = &http.Client{
		Transport:     &http.Transport{},
		Timeout:       35 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
)

func warmupLoopbackURL(port int) string {
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

// Verify the configured port serves this plugin instance before forwarding
// any credential. This request itself is unauthenticated.
func checkWarmupLoopback(base string) error {
	resp, err := warmupLoopbackClient.Get(base + "/v0/resource/plugins/codex-reorder/dashboard?instance=1")
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNoContent && resp.Header.Get(warmupLoopbackHeader) == warmupInstance {
			return nil
		}
	}
	return errors.New("无法核对本机 CPA，请检查 warmup_management_port")
}

type warmupCaller struct {
	scope string
	model string
}

// authorizeWarmup authenticates the dedicated key through CPA's normal HTTP
// middleware and confirms it can see only the requested model. The key itself
// is never sent in the model-execution callback.
func authorizeWarmup(base, keyFile, model string) (warmupCaller, error) {
	var caller warmupCaller
	if keyFile == "" {
		return caller, nil
	}
	file, err := os.Open(keyFile)
	if err != nil {
		return caller, errors.New("无法读取开窗专用 Key 文件，请检查 warmup_api_key_file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, warmupMaxKeyBytes+1))
	file.Close()
	key := strings.TrimSpace(string(raw))
	if err != nil || len(raw) > warmupMaxKeyBytes || key == "" || strings.ContainsAny(key, "\r\n") {
		return caller, errors.New("开窗专用 Key 文件无效，请检查 warmup_api_key_file")
	}
	if err := checkWarmupLoopback(base); err != nil {
		return caller, err
	}
	req, err := http.NewRequest(http.MethodGet, base+"/v1/models", nil)
	if err != nil {
		return caller, errors.New("无法构造开窗权限校验请求")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := warmupLoopbackClient.Do(req)
	if err != nil {
		return caller, errors.New("无法连接本机 CPA 校验开窗 Key")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return caller, fmt.Errorf("CPA 开窗专用 Key 校验失败（HTTP %d）", resp.StatusCode)
	}
	var catalog struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&catalog); err != nil {
		return caller, errors.New("CPA 返回了无效的模型目录，无法校验开窗权限")
	}
	if len(catalog.Data) == 0 {
		return caller, fmt.Errorf("开窗专用 Key 未获授权使用模型 %s", model)
	}
	for _, item := range catalog.Data {
		if item.ID != model {
			return caller, fmt.Errorf("开窗专用 Key 的模型权限应仅包含 %s", model)
		}
	}
	// Same caller scope as CPA's authenticated HTTP path.
	sum := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00" + key))
	return warmupCaller{scope: hex.EncodeToString(sum[:]), model: model}, nil
}
