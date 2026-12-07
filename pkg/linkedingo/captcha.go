// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2025 Sumner Evans
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package linkedingo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// DefaultLinkedInRecaptchaSitekey is the v2 (checkbox) key LinkedIn uses on the
// login checkpoint. The sitekey is injected client-side and never appears in the
// served HTML, so it cannot be scraped; the value is stable across sessions.
//
// Kept in the protocol package so every caller (the Matrix bridge, the omni
// gateway) falls back to the same value instead of each hardcoding its own.
const DefaultLinkedInRecaptchaSitekey = "6Lc7CQMTAAAAAIL84V_tPRYEWZtljsJQJZ5jSijw"

// DefaultTwoCaptchaBaseURL is 2captcha's task-based API host.
const DefaultTwoCaptchaBaseURL = "https://api.2captcha.com"

// TwoCaptchaSolver solves LinkedIn's reCAPTCHA checkpoint through 2captcha.
//
// It uses the **task-based** API (createTask/getTaskResult), not the legacy
// in.php/res.php flow: the legacy endpoint silently treats an Enterprise
// sitekey as v3 and returns a token the LinkedIn server rejects. The bridge
// learned this the hard way, so the gateway uses the same path.
type TwoCaptchaSolver struct {
	APIKey  string
	BaseURL string
	Timeout time.Duration
	Poll    time.Duration
	// DefaultSitekey used when the checkpoint page did not expose one
	// (LinkedIn injects it via JS). Empty means DefaultLinkedInRecaptchaSitekey.
	DefaultSitekey string
	// HTTPClient optional; defaults to a 30s-timeout client honouring the
	// environment proxy.
	HTTPClient *http.Client
}

// NewTwoCaptchaSolver constructs a solver with sane defaults.
func NewTwoCaptchaSolver(apiKey string, timeout, poll time.Duration) *TwoCaptchaSolver {
	if timeout <= 0 {
		timeout = 4 * time.Minute
	}
	if poll <= 0 {
		poll = 5 * time.Second
	}
	return &TwoCaptchaSolver{
		APIKey:         apiKey,
		BaseURL:        DefaultTwoCaptchaBaseURL,
		Timeout:        timeout,
		Poll:           poll,
		DefaultSitekey: DefaultLinkedInRecaptchaSitekey,
		HTTPClient:     &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}},
	}
}

// Name identifies the solver in logs and events.
func (s *TwoCaptchaSolver) Name() string { return "2captcha" }

type twoCaptchaCreateTaskResponse struct {
	ErrorID   int    `json:"errorId"`
	ErrorCode string `json:"errorCode"`
	ErrorDesc string `json:"errorDescription"`
	TaskID    int64  `json:"taskId"`
}

type twoCaptchaResultResponse struct {
	ErrorID   int    `json:"errorId"`
	ErrorCode string `json:"errorCode"`
	ErrorDesc string `json:"errorDescription"`
	Status    string `json:"status"`
	Solution  struct {
		Token              string `json:"token"`
		GRecaptchaResponse string `json:"gRecaptchaResponse"`
	} `json:"solution"`
}

// SolveRecaptcha returns a g-recaptcha-response token for the given challenge.
//
// sitekey may be empty (LinkedIn's is JS-injected); the solver falls back to
// DefaultSitekey. pageURL must be the absolute checkpoint URL.
func (s *TwoCaptchaSolver) SolveRecaptcha(ctx context.Context, sitekey, pageURL string) (string, error) {
	if s == nil || s.APIKey == "" {
		return "", fmt.Errorf("2captcha: api key 未配置")
	}
	if pageURL == "" {
		return "", fmt.Errorf("2captcha: pageURL 为空")
	}
	if sitekey == "" {
		sitekey = s.DefaultSitekey
	}
	if sitekey == "" {
		return "", fmt.Errorf("2captcha: sitekey 为空且没有兜底值")
	}
	base := s.BaseURL
	if base == "" {
		base = DefaultTwoCaptchaBaseURL
	}
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
	}

	taskID, err := s.createTask(ctx, client, base, sitekey, pageURL)
	if err != nil {
		return "", err
	}

	deadline := time.Now().Add(s.Timeout)
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("2captcha: 等待 token 超时（task=%d）", taskID)
		}
		select {
		case <-time.After(s.Poll):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		token, ready, err := s.fetchResult(ctx, client, base, taskID)
		if err != nil {
			return "", err
		}
		if ready {
			return token, nil
		}
	}
}

// createTask POST /createTask.
func (s *TwoCaptchaSolver) createTask(ctx context.Context, client *http.Client, base, sitekey, pageURL string) (int64, error) {
	body, err := json.Marshal(map[string]any{
		"clientKey": s.APIKey,
		"task": map[string]any{
			"type":        "RecaptchaV2TaskProxyless",
			"websiteURL":  pageURL,
			"websiteKey":  sitekey,
			"isInvisible": false,
		},
	})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/createTask", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("2captcha createTask: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	var created twoCaptchaCreateTaskResponse
	if err := json.Unmarshal(raw, &created); err != nil {
		return 0, fmt.Errorf("2captcha createTask decode: %w (body: %s)", err, raw)
	}
	if created.ErrorID != 0 || created.TaskID == 0 {
		return 0, fmt.Errorf("2captcha createTask failed: %s (%s)", created.ErrorCode, created.ErrorDesc)
	}
	return created.TaskID, nil
}

// fetchResult POST /getTaskResult；ready=false 表示还在处理。
func (s *TwoCaptchaSolver) fetchResult(ctx context.Context, client *http.Client, base string, taskID int64) (string, bool, error) {
	body, _ := json.Marshal(map[string]any{"clientKey": s.APIKey, "taskId": taskID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/getTaskResult", bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		// 轮询期网络抖动不算失败：交给外层继续等
		return "", false, nil
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	var result twoCaptchaResultResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", false, nil
	}
	if result.ErrorID != 0 {
		return "", false, fmt.Errorf("2captcha error: %s (%s)", result.ErrorCode, result.ErrorDesc)
	}
	if result.Status != "ready" {
		return "", false, nil
	}
	token := result.Solution.GRecaptchaResponse
	if token == "" {
		token = result.Solution.Token
	}
	if token == "" {
		return "", false, fmt.Errorf("2captcha: 返回空 token（task=%d）", taskID)
	}
	return token, true, nil
}
