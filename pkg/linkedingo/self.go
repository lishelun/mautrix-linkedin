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
	// LinkedIn 的 /me 有两种返回结构（取决于服务端下发哪种 deco）：
	//   新版：{"data":{"miniProfile":{"entityUrn":"urn:li:fs_miniProfile:..."}}}
	//   旧版：{"data":{"*miniProfile":"urn:li:fs_miniProfile:..."},
	//          "included":[{"dashEntityUrn":"urn:li:fsd_profile:..."}]}
	// 旧版没有 data.entityUrn，之前只按新版解析 ⇒ 抛「profile.entityUrn 为空」
	// （2026-12-11 实测：cookie 有效但认不出身份，绑定后立刻失败）。
	var raw struct {
		Data struct {
			MiniProfileURN string       `json:"*miniProfile"`
			EntityURN      string       `json:"entityUrn"`
			DashEntityURN  string       `json:"dashEntityUrn"`
			MiniProfileObj *MiniProfile `json:"miniProfile"`
		} `json:"data"`
		Included []struct {
			EntityURN        string `json:"entityUrn"`
			DashEntityURN    string `json:"dashEntityUrn"`
			FirstName        string `json:"firstName"`
			LastName         string `json:"lastName"`
			PublicIdentifier string `json:"publicIdentifier"`
		} `json:"included"`
	}
	if _, err := c.newAuthedRequest(http.MethodGet, linkedInVoyagerCommonMeURL).
		WithCSRF().
		WithXLIHeaders().
		Do(ctx, &raw); err != nil {
		return nil, err
	}
	profile := UserProfile{}
	if raw.Data.MiniProfileObj != nil {
		profile.MiniProfile = *raw.Data.MiniProfileObj
	}
	m := &profile.MiniProfile
	if m.FirstName == "" && len(raw.Included) > 0 {
		m.FirstName = raw.Included[0].FirstName
		m.LastName = raw.Included[0].LastName
		m.PublicIdentifier = raw.Included[0].PublicIdentifier
	}
	if m.EntityURN.IsEmpty() {
		switch {
		case raw.Data.EntityURN != "":
			m.EntityURN = NewURN(raw.Data.EntityURN)
		case raw.Data.DashEntityURN != "":
			m.EntityURN = NewURN(raw.Data.DashEntityURN)
			m.DashEntityURN = m.EntityURN
		case len(raw.Included) > 0 && raw.Included[0].DashEntityURN != "":
			m.EntityURN = NewURN(raw.Included[0].DashEntityURN)
			m.DashEntityURN = m.EntityURN
		case raw.Data.MiniProfileURN != "":
			m.EntityURN = NewURN(raw.Data.MiniProfileURN)
		}
	}
	return &profile, nil
}

func (c *Client) GetCurrentUserProfileLegacy(ctx context.Context) (*UserProfile, error) {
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
