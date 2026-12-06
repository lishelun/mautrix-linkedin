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

package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

// defaultLinkedInRecaptchaSitekey is the v2 (checkbox) key LinkedIn uses on the
// login checkpoint. The sitekey is injected client-side and never appears in the
// served HTML, so it cannot be scraped; the value is stable across sessions.
const defaultLinkedInRecaptchaSitekey = "6Lc7CQMTAAAAAIL84V_tPRYEWZtljsJQJZ5jSijw"

// twoCaptchaBaseURL is overridable for testing.
var twoCaptchaBaseURL = "https://api.2captcha.com"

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

// solveRecaptchaForLinkedIn obtains a reCAPTCHA token from 2captcha for the
// checkpoint's challenge. It uses the task-based API (createTask/getTaskResult),
// which differs from the legacy in.php/res.php flow: only the task-based
// endpoints let the caller state that this is a v2 challenge, and the legacy
// endpoint silently treats an Enterprise sitekey as v3 and returns a token the
// server rejects.
func solveRecaptchaForLinkedIn(ctx context.Context, checkpoint *linkedingo.PasswordCheckpoint) (string, error) {
	apiKey := os.Getenv("TWOCAPTCHA_KEY")
	if apiKey == "" {
		return "", fmt.Errorf("TWOCAPTCHA_KEY is not set")
	}
	sitekey := checkpoint.RecaptchaSitekey()
	if sitekey == "" {
		sitekey = defaultLinkedInRecaptchaSitekey
	}
	pageURL := "https://www.linkedin.com" + checkpoint.Path()

	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment},
	}

	createBody, err := json.Marshal(map[string]any{
		"clientKey": apiKey,
		"task": map[string]any{
			"type":        "RecaptchaV2TaskProxyless",
			"websiteURL":  pageURL,
			"websiteKey":  sitekey,
			"isInvisible": false,
		},
	})
	if err != nil {
		return "", err
	}
	createReq, err := http.NewRequestWithContext(ctx, http.MethodPost, twoCaptchaBaseURL+"/createTask", bytes.NewReader(createBody))
	if err != nil {
		return "", err
	}
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := client.Do(createReq)
	if err != nil {
		return "", fmt.Errorf("2captcha createTask: %w", err)
	}
	createRaw, _ := io.ReadAll(io.LimitReader(createResp.Body, 1<<16))
	createResp.Body.Close()
	var created twoCaptchaCreateTaskResponse
	if err := json.Unmarshal(createRaw, &created); err != nil {
		return "", fmt.Errorf("2captcha createTask decode: %w (body: %s)", err, createRaw)
	}
	if created.ErrorID != 0 || created.TaskID == 0 {
		return "", fmt.Errorf("2captcha createTask failed: %s (%s)", created.ErrorCode, created.ErrorDesc)
	}

	// Poll until the task is ready. LinkedIn's challenge tokens stay valid for a
	// couple of minutes, so the window is generous but bounded.
	deadline := time.Now().Add(4 * time.Minute)
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("2captcha timed out waiting for task %d", created.TaskID)
		}
		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
			return "", ctx.Err()
		}

		pollBody, _ := json.Marshal(map[string]any{
			"clientKey": apiKey,
			"taskId":    created.TaskID,
		})
		pollReq, err := http.NewRequestWithContext(ctx, http.MethodPost, twoCaptchaBaseURL+"/getTaskResult", bytes.NewReader(pollBody))
		if err != nil {
			return "", err
		}
		pollReq.Header.Set("Content-Type", "application/json")
		pollResp, err := client.Do(pollReq)
		if err != nil {
			continue
		}
		pollRaw, _ := io.ReadAll(io.LimitReader(pollResp.Body, 1<<16))
		pollResp.Body.Close()

		var result twoCaptchaResultResponse
		if err := json.Unmarshal(pollRaw, &result); err != nil {
			continue
		}
		if result.ErrorID != 0 {
			return "", fmt.Errorf("2captcha error: %s (%s)", result.ErrorCode, result.ErrorDesc)
		}
		if result.Status == "ready" {
			token := result.Solution.GRecaptchaResponse
			if token == "" {
				token = result.Solution.Token
			}
			if token == "" {
				return "", fmt.Errorf("2captcha returned an empty token")
			}
			return token, nil
		}
		// status == "processing" → keep polling
	}
}
