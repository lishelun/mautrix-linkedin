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
	"net/http"
)

type Picture struct {
	VectorImage *VectorImage `json:"com.linkedin.common.VectorImage,omitempty"`
}

type MiniProfile struct {
	FirstName        string `json:"firstName"`
	LastName         string `json:"lastName"`
	Occupation       string `json:"occupation"`
	PublicIdentifier string `json:"publicIdentifier"`
	Memorialized     bool   `json:"memorialized"`

	EntityURN     URN `json:"entityUrn"`
	DashEntityURN URN `json:"dashEntityUrn"`

	TrackingID string `json:"trackingId"`

	Picture Picture `json:"picture,omitempty"`
}

type UserProfile struct {
	MiniProfile MiniProfile `json:"miniProfile"`
}

func (c *Client) GetCurrentUserProfile(ctx context.Context) (*UserProfile, error) {
	var profile UserProfile
	// 必须带完整 XLI 头 + Accept：只带 csrf 的话 LinkedIn 会判定异常，
	// 直接回 Set-Cookie: li_at=delete me 把会话作废（2026-12-10 实测，
	// LI_REQ 快照里这条请求只有 6 个头）。
	_, err := c.newAuthedRequest(http.MethodGet, linkedInVoyagerCommonMeURL).
		WithCSRF().
		WithXLIHeaders().
		Do(ctx, &profile)
	if err != nil {
		return nil, err
	}

	return &profile, nil
}

func (c *Client) Logout(ctx context.Context) error {
	c.loggedOut.Store(true)
	_, err := c.newAuthedRequest(http.MethodGet, linkedInLogoutURL).
		WithQueryParam("csrfToken", c.getCSRFToken()).
		Do(ctx, nil)
	return err
}
