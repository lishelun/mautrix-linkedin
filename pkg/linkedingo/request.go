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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exerrors"
)

func (c *Client) getCSRFToken() string {
	return c.jar.GetCookie(LinkedInCookieJSESSIONID)
}

var headerProbeOnce sync.Once

type authedRequest struct {
	parseErr error

	method      string
	url         *url.URL
	header      http.Header
	queryParams url.Values
	rawQuery    string
	body        io.Reader

	skipSessionCheck bool
	retryThrottled   bool

	client *Client
}

var (
	ErrTokenInvalidated = errors.New("access token is no longer valid")
)

// ResponseError is returned when LinkedIn answers with a non-2xx status. It is a typed
// error so callers can branch on the status code instead of parsing the message.
type ResponseError struct {
	StatusCode       int
	Code             string
	ServiceErrorCode int
	ExceptionClass   string
}

func (re *ResponseError) Error() string {
	var details []string
	if re.Code != "" {
		details = append(details, "code "+re.Code)
	}
	if re.ServiceErrorCode != 0 {
		details = append(details, fmt.Sprintf("service error code %d", re.ServiceErrorCode))
	}
	if re.ExceptionClass != "" {
		details = append(details, "exception "+re.ExceptionClass)
	}
	if len(details) > 0 {
		return fmt.Sprintf("unexpected status code %d (%s)", re.StatusCode, strings.Join(details, ", "))
	}
	return fmt.Sprintf("unexpected status code %d", re.StatusCode)
}

var errorTokenRegex = regexp.MustCompile(`^[A-Za-z0-9_.$-]{1,128}$`)

type errorResponseBody struct {
	Code             string             `json:"code"`
	ServiceErrorCode int                `json:"serviceErrorCode"`
	ExceptionClass   string             `json:"exceptionClass"`
	Data             *errorResponseBody `json:"data"`
}

func (re *ResponseError) readBody(body io.Reader) {
	var parsed errorResponseBody
	if json.NewDecoder(io.LimitReader(body, 64*1024)).Decode(&parsed) != nil {
		return
	}
	if parsed.Data != nil && parsed.Code == "" && parsed.ServiceErrorCode == 0 && parsed.ExceptionClass == "" {
		parsed = *parsed.Data
	}
	if errorTokenRegex.MatchString(parsed.Code) {
		re.Code = parsed.Code
	}
	re.ServiceErrorCode = parsed.ServiceErrorCode
	if errorTokenRegex.MatchString(parsed.ExceptionClass) {
		re.ExceptionClass = parsed.ExceptionClass
	}
}

func (c *Client) checkHTTPRedirect(req *http.Request, via []*http.Request) error {
	if req.Response == nil {
		return nil
	}
	respCookies := req.Response.Cookies()
	for _, cookie := range respCookies {
		if cookie.Name == "li_at" && (cookie.Expires.Unix() == 0 || cookie.Value == "delete me") {
			// 排障：把「被删 cookie 的那一刻」完整打出来 —— 状态码、跳转目标、
			// 本次请求带了哪些 cookie。只有这些能判断 LinkedIn 是判「未登录」
			// 还是判「指纹/头不对」。
			loc := req.Response.Header.Get("Location")
			ck := req.Header.Get("Cookie")
			names := make([]string, 0, 8)
			for _, part := range strings.Split(ck, "; ") {
				if i := strings.IndexByte(part, '='); i > 0 {
					names = append(names, fmt.Sprintf("%s(%d)", part[:i], len(part)-i-1))
				}
			}
			fmt.Fprintf(os.Stderr, "LI_DEL status=%d url=%s location=%s ua=%q csrf=%q cookie=%s\n",
				req.Response.StatusCode, req.URL.Path, loc,
				req.Header.Get("User-Agent"), req.Header.Get("csrf-token"),
				strings.Join(names, ","))
			return fmt.Errorf("%w: %s cookie was deleted", ErrTokenInvalidated, cookie.Name)
		}
	}
	// Don't allow redirects
	return http.ErrUseLastResponse
}

func (c *Client) newAuthedRequest(method, urlStr string) *authedRequest {
	if c == nil {
		return nil
	}
	ar := authedRequest{header: c.browserHeaders.Clone(), method: method, client: c}
	ar.url, ar.parseErr = url.Parse(urlStr)

	if ar.parseErr == nil {
		ar.queryParams = ar.url.Query()
	} else {
		ar.queryParams = url.Values{}
	}

	// Add default headers for every request
	ar.header.Add("Accept-Language", "en-US,en;q=0.9")

	return &ar
}

func (a *authedRequest) WithHeader(key, value string) *authedRequest {
	if a == nil {
		return nil
	}
	a.header.Set(key, value)
	return a
}

// WithQueryParam adds a query parameter to the request. If a raw query is set
// with [authedRequest.WithRawQuery], this will be ignored.
func (a *authedRequest) WithQueryParam(key, value string) *authedRequest {
	if a == nil {
		return nil
	}
	a.queryParams.Add(key, value)
	return a
}

func (a *authedRequest) WithRawQuery(raw string) *authedRequest {
	if a == nil {
		return nil
	}
	a.rawQuery = raw
	return a
}

func (a *authedRequest) WithGraphQLQuery(queryID string, variables map[string]string) *authedRequest {
	if a == nil {
		return nil
	}
	a.WithHeader("accept", contentTypeGraphQL)
	a.WithCSRF()
	a.WithXLIHeaders()

	var queryStr strings.Builder
	queryStr.WriteString("queryId=")
	queryStr.WriteString(queryID)
	queryStr.WriteString("&variables=")
	queryStr.WriteString(queriesToString(variables))
	a.rawQuery = queryStr.String()
	return a
}

func (a *authedRequest) WithCSRF() *authedRequest {
	if a == nil {
		return nil
	}
	return a.WithHeader("csrf-token", a.client.getCSRFToken())
}

// WithThrottleRetry retries 429 and 500 like the other transient 50x statuses.
// LinkedIn answers a burst of conversation deletes with 500 instead of 429.
func (a *authedRequest) WithThrottleRetry() *authedRequest {
	if a == nil {
		return nil
	}
	a.retryThrottled = true
	return a
}

func (a *authedRequest) WithoutSessionCheck() *authedRequest {
	if a == nil {
		return nil
	}
	a.skipSessionCheck = true
	return a
}

func (a *authedRequest) WithJSONPayload(payload any) *authedRequest {
	if a == nil {
		return nil
	}
	a.body = bytes.NewReader(exerrors.Must(json.Marshal(payload)))
	return a
}

func (a *authedRequest) WithBody(r io.Reader) *authedRequest {
	if a == nil {
		return nil
	}
	a.body = r
	return a
}

func (a *authedRequest) WithContentType(contentType string) *authedRequest {
	return a.WithHeader("content-type", contentType)
}

func (a *authedRequest) WithXLIHeaders() *authedRequest {
	if a == nil {
		return nil
	}
	return a.
		WithHeader("Accept", "application/vnd.linkedin.normalized+json+2.1").
		WithHeader("Referer", linkedInMessagingBaseURL+"/").
		WithHeader("X-LI-Page-Instance", a.client.pageInstance).
		WithHeader("X-LI-Track", a.client.xLITrack).
		WithHeader("X-Li-Lang", "en_US").
		WithHeader("X-RestLI-Protocol-Version", "2.0.0")
}

func (a *authedRequest) WithRealtimeConnectHeaders() *authedRequest {
	if a == nil {
		return nil
	}
	return a.
		WithHeader("Priority", "u=1, i").
		WithHeader("Sec-Fetch-Dest", "empty").
		WithHeader("Sec-Fetch-Mode", "cors").
		WithHeader("Sec-Fetch-Site", "same-origin").
		WithHeader("X-LI-Accept", contentTypeJSONLinkedInNormalized).
		WithHeader("X-LI-Query-Accept", contentTypeGraphQL).
		WithHeader("X-LI-Query-Map", realtimeQueryMap).
		WithHeader("X-LI-Recipe-Accept", contentTypeJSONLinkedInNormalized).
		WithHeader("X-LI-Recipe-Map", realtimeRecipeMap).
		WithHeader("X-LI-Realtime-Session", a.client.realtimeSessionID.String()).
		WithXLIHeaders()
}

func (a *authedRequest) WithWebpageHeaders() *authedRequest {
	if a == nil {
		return nil
	}
	return a.
		WithHeader("Priority", "u=0, i").
		WithHeader("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7").
		WithHeader("Cache-Control", "max-age=0").
		WithHeader("Sec-Fetch-Dest", "document").
		WithHeader("Sec-Fetch-Mode", "navigate").
		WithHeader("Sec-Fetch-Site", "none").
		WithHeader("Sec-Fetch-User", "?1").
		WithHeader("Upgrade-Insecure-Requests", "1")
}

var reqIDCounter atomic.Int64
var ErrClientIsNil = errors.New("client is nil")
var ErrMissingGraphQLData = errors.New("graphql response is missing data")

func (a *authedRequest) DoRaw(ctx context.Context) (*http.Response, error) {
	if a == nil {
		return nil, ErrClientIsNil
	}
	if a.parseErr != nil {
		return nil, a.parseErr
	}
	if a.rawQuery != "" {
		a.url.RawQuery = a.rawQuery
	} else {
		_, ok := a.queryParams["v"]
		if ok {
			//avoid rearrange URL parameter to alphabetical order
		} else {
			a.url.RawQuery = a.queryParams.Encode()
		}
	}

	reqID := reqIDCounter.Add(1)
	log := zerolog.Ctx(ctx).With().
		Int64("req_id", reqID).
		Str("method", a.method).
		Stringer("url", a.url).
		Logger()
	ctx = log.WithContext(ctx)

	retryIn := 2 * time.Second
	for retryCount := 0; ; retryCount++ {
		start := time.Now()
		resp, err := a.doRawRetry(ctx)
		dur := time.Since(start)
		if errors.Is(err, context.Canceled) {
			return nil, err
		} else if errors.Is(err, ErrTokenInvalidated) {
			logEvt := log.Error()
			if resp != nil {
				_ = resp.Body.Close()
				logEvt.Int("status", resp.StatusCode)
			}
			logEvt.Err(err).
				Dur("duration", dur).
				Msg("Failed to send request")
			return nil, err
		} else if err != nil {
			if retryCount >= 5 {
				log.Err(err).
					Dur("duration", dur).
					Msg("Failed to send request, not retrying anymore")
				return nil, err
			}
			log.Warn().Err(err).
				Dur("duration", dur).
				Dur("retry_in", retryIn).
				Msg("Failed to send request, retrying")
		} else if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout ||
			a.retryThrottled && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusInternalServerError) {
			if retryCount >= 5 {
				log.Error().
					Dur("duration", dur).
					Int("status", resp.StatusCode).
					Msg("Retryable HTTP status while sending request, not retrying anymore")
				return resp, nil
			}
			log.Warn().
				Dur("duration", dur).
				Int("status", resp.StatusCode).
				Dur("retry_in", retryIn).
				Msg("Retryable HTTP status while sending request, retrying")
		} else {
			log.Debug().
				Int("status", resp.StatusCode).
				Dur("duration", dur).
				Msg("Request completed")
			return resp, nil
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(retryIn):
		}
		retryIn *= 2
	}
}

func (a *authedRequest) doRawRetry(ctx context.Context) (*http.Response, error) {
	if seeker, ok := a.body.(io.Seeker); ok {
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("failed to rewind request body: %w", err)
		}
	}
	body := a.body
	if _, ok := body.(io.Closer); ok {
		// The transport closes request bodies, which would break the rewind above on the next attempt.
		body = io.NopCloser(body)
	}
	req, err := http.NewRequestWithContext(ctx, a.method, a.url.String(), body)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare request: %w", err)
	}
	req.Header = a.header

	// 排障：打印**第一次** Voyager 请求实际发出的头（Cookie 脱敏）。
	// 2026-12-10：同一批 cookie 用 curl / 本地 Go 都 200，服务器进程却 401，
	// 只有把头逐项对照才能找出差异（UA、sec-ch-*、x-li-*、csrf 等）。
	headerProbeOnce.Do(func() {
		names := make([]string, 0, len(req.Header))
		for k := range req.Header {
			names = append(names, k)
		}
		sort.Strings(names)
		vals := make([]string, 0, len(names))
		for _, k := range names {
			v := req.Header.Get(k)
			if strings.EqualFold(k, "cookie") && len(v) > 12 {
				v = v[:12] + "…(len=" + strconv.Itoa(len(v)) + ")"
			}
			vals = append(vals, k+"="+v)
		}
		fmt.Fprintf(os.Stderr, "LI_REQ %s %s jar_li_at=%d jar_jsid=%d headers=[%s]\n",
			a.method, a.url.Path,
			len(a.client.jar.GetCookie("li_at")), len(a.client.jar.GetCookie(LinkedInCookieJSESSIONID)),
			strings.Join(vals, " | "))
	})

	resp, err := a.client.http.Do(req)
	if err == nil && resp != nil && resp.StatusCode >= 300 {
		// 排障（2026-12-10）：401 到底是 csrf、会话过期还是 challenge，
		// 只能看响应体。这里读出前 8KB 记日志，再把 body 还原给调用方。
		peek, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(peek))
		dumpRequestContext(req, a.client, resp, peek)
	}
	if err != nil {
		err = fmt.Errorf("failed to send request: %w", err)
		if errors.Is(err, ErrTokenInvalidated) {
			a.client.onAuthRejected(ctx, err)
		}
		return nil, err
	}
	// Signed media URLs answer 401 once they expire, so only requests authenticated by the session count.
	if resp.StatusCode == http.StatusUnauthorized && a.header.Get("csrf-token") != "" && !a.skipSessionCheck {
		a.client.onAuthRejected(ctx, fmt.Errorf("%s %s: %w", a.method, a.url.Path, &ResponseError{StatusCode: resp.StatusCode}))
	}
	return resp, nil
}

func (a *authedRequest) Do(ctx context.Context, out any) (*http.Response, error) {
	resp, err := a.DoRaw(ctx)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		respErr := &ResponseError{StatusCode: resp.StatusCode}
		if resp.StatusCode >= 400 {
			respErr.readBody(resp.Body)
		}
		return resp, respErr
	}

	if out == nil {
		return resp, nil
	}

	err = json.NewDecoder(resp.Body).Decode(out)
	if err != nil {
		return resp, fmt.Errorf("failed to decode response body: %w", err)
	}
	return resp, nil
}

func queriesToString(queries map[string]string) string {
	var queryStr strings.Builder
	queryStr.WriteString("(")
	first := true
	for k, v := range queries {
		if v == "" {
			continue
		}
		if !first {
			queryStr.WriteString(",")
		}
		first = false
		queryStr.WriteString(k)
		queryStr.WriteByte(':')
		queryStr.WriteString(v)
	}
	queryStr.WriteString(")")
	return queryStr.String()
}

// dumpRequestContext 打印一次失败请求的完整上下文。
//
// 目的：不再靠猜。包含
//   - 调用链（谁触发的这次请求）
//   - 方法与 URL、状态码
//   - 全部请求头（Cookie 只打「名=长度」，避免把会话凭证写进日志）
//   - jar 里的 cookie 名与长度（确认真正带上了哪些）
//   - 响应体前 600 字节（LinkedIn 的 serviceErrorCode / status 就在这里）
func dumpRequestContext(req *http.Request, cli *Client, resp *http.Response, body []byte) {
	var pcs [12]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	chain := make([]string, 0, 4)
	for {
		f, more := frames.Next()
		if !strings.Contains(f.Function, "runtime.") && !strings.Contains(f.Function, "dumpRequestContext") {
			short := f.Function
			if i := strings.LastIndex(short, "/"); i >= 0 {
				short = short[i+1:]
			}
			chain = append(chain, fmt.Sprintf("%s@%d", short, f.Line))
			if len(chain) >= 4 {
				break
			}
		}
		if !more {
			break
		}
	}
	cookieDetail := ""
	if ck := req.Header.Get("Cookie"); ck != "" {
		parts := strings.Split(ck, "; ")
		names := make([]string, 0, len(parts))
		for _, p := range parts {
			if i := strings.IndexByte(p, '='); i > 0 {
				names = append(names, fmt.Sprintf("%s(%d)", p[:i], len(p)-i-1))
			}
		}
		cookieDetail = strings.Join(names, ",")
	} else {
		cookieDetail = "<无 Cookie 头>"
	}
	head := body
	if len(head) > 600 {
		head = head[:600]
	}
	loc := resp.Header.Get("Location")
	if loc != "" {
		head = append([]byte("location="+loc+" | "), head...)
		if len(head) > 600 {
			head = head[:600]
		}
	}
	fmt.Fprintf(os.Stderr, "LI_CTX method=%s url=%s status=%d chain=[%s] cookie=%s li_at_len=%d jsid_len=%d body=%.600s\n",
		req.Method, req.URL.Path, resp.StatusCode, strings.Join(chain, " <- "),
		cookieDetail,
		len(cli.jar.GetCookie("li_at")), len(cli.jar.GetCookie(LinkedInCookieJSESSIONID)),
		string(head))
}
