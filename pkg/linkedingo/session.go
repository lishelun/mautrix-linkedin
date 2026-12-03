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
	"context"
	"io"
	"net/http"
)

// WarmUpSession performs a page load so LinkedIn can issue the session cookies a
// bare li_at is missing (JSESSIONID, bcookie, bmid, ...). Responses are useless
// here; the point is the Set-Cookie headers, which the client's jar stores
// automatically.
//
// This is what lets an operator supply only li_at: the API surface needs a CSRF
// token derived from JSESSIONID, and only a page request delivers one.
func (c *Client) WarmUpSession(ctx context.Context) error {
	if c == nil {
		return ErrClientIsNil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.linkedin.com/feed/", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-User", "?1")
	req.Header.Set("Upgrade-Insecure-Requests", "1")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return nil
}

// HasSessionCookie reports whether the jar already holds a JSESSIONID, which is
// required for the CSRF token on write requests.
func (c *Client) HasSessionCookie() bool {
	if c == nil || c.jar == nil {
		return false
	}
	return c.jar.GetCookie(LinkedInCookieJSESSIONID) != ""
}
