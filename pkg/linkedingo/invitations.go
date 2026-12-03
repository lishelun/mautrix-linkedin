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
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
)

const (
	linkedInVoyagerRelationshipsURL = "https://www.linkedin.com/voyager/api/voyagerRelationshipsDashMemberRelationships"
	invitationDecorationID          = "com.linkedin.voyager.dash.deco.relationships.InvitationCreationResultWithInvitee-2"

	// InvitationNoteMaxLength is LinkedIn's cap on the note attached to an
	// invitation request.
	InvitationNoteMaxLength = 300
)

type invitationPayload struct {
	Invitee       invitationInvitee `json:"invitee"`
	CustomMessage string            `json:"customMessage,omitempty"`
}

type invitationInvitee struct {
	InviteeUnion invitationInviteeUnion `json:"inviteeUnion"`
}

type invitationInviteeUnion struct {
	MemberProfile string `json:"memberProfile"`
}

// SendInvitation sends a connection request (a "friend request") to a profile.
//
// Note that LinkedIn only lets the invitee accept. The sender cannot establish a
// 1st-degree connection unilaterally, so a nil error means "invitation
// delivered", not "connected". Sending direct messages still requires the
// invitee to accept first.
func (c *Client) SendInvitation(ctx context.Context, profileURN URN, note string) error {
	if c == nil {
		return ErrClientIsNil
	}
	if len([]rune(note)) > InvitationNoteMaxLength {
		return errors.New("invitation note exceeds 300 characters")
	}
	payload := invitationPayload{
		Invitee: invitationInvitee{
			InviteeUnion: invitationInviteeUnion{
				MemberProfile: profileURN.String(),
			},
		},
		CustomMessage: note,
	}
	var out map[string]any
	_, err := c.newAuthedRequest(http.MethodPost, linkedInVoyagerRelationshipsURL).
		WithQueryParam("action", "verifyQuotaAndCreateV2").
		WithQueryParam("decorationId", invitationDecorationID).
		WithJSONPayload(payload).
		WithContentType(contentTypeJSONPlaintextUTF8).
		WithCSRF().
		WithXLIHeaders().
		Do(ctx, &out)
	return err
}

const (
	linkedInVoyagerInvitationViewsURL     = "https://www.linkedin.com/voyager/api/relationships/invitationViews"
	linkedInVoyagerSentInvitationViewsURL = "https://www.linkedin.com/voyager/api/relationships/sentInvitationViewsV2"
	linkedInVoyagerInvitationsURL         = "https://www.linkedin.com/voyager/api/relationships/invitations"
)

// ListReceivedInvitations returns LinkedIn's raw response for pending inbound
// connection invitations. The payload shape is not modelled yet, so callers get
// the JSON as-is; each entry carries the id and shared secret needed to accept or
// reject.
func (c *Client) ListReceivedInvitations(ctx context.Context, start, count int) ([]byte, error) {
	if c == nil {
		return nil, ErrClientIsNil
	}
	if count <= 0 {
		count = 50
	}
	var raw json.RawMessage
	_, err := c.newAuthedRequest(http.MethodGet, linkedInVoyagerInvitationViewsURL).
		WithQueryParam("start", strconv.Itoa(start)).
		WithQueryParam("count", strconv.Itoa(count)).
		WithQueryParam("includeInsights", "true").
		WithQueryParam("q", "receivedInvitation").
		WithCSRF().
		WithXLIHeaders().
		Do(ctx, &raw)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// ListSentInvitations returns LinkedIn's raw response for invitations this
// account has sent, which is what withdraw needs in order to find their ids.
func (c *Client) ListSentInvitations(ctx context.Context, start, count int) ([]byte, error) {
	if c == nil {
		return nil, ErrClientIsNil
	}
	if count <= 0 {
		count = 50
	}
	var raw json.RawMessage
	_, err := c.newAuthedRequest(http.MethodGet, linkedInVoyagerSentInvitationViewsURL).
		WithQueryParam("start", strconv.Itoa(start)).
		WithQueryParam("count", strconv.Itoa(count)).
		WithQueryParam("invitationType", "CONNECTION").
		WithQueryParam("q", "invitationType").
		WithCSRF().
		WithXLIHeaders().
		Do(ctx, &raw)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func (c *Client) respondToInvitation(ctx context.Context, action, id, secret string) error {
	if c == nil {
		return ErrClientIsNil
	}
	if id == "" {
		return errors.New("invitation id is required")
	}
	payload := map[string]any{
		"invitationId":        id,
		"isGenericInvitation": false,
	}
	if secret != "" {
		payload["invitationSharedSecret"] = secret
	}
	_, err := c.newAuthedRequest(http.MethodPost, linkedInVoyagerInvitationsURL+"/"+url.PathEscape(id)).
		WithQueryParam("action", action).
		WithJSONPayload(payload).
		WithCSRF().
		WithContentType(contentTypeJSONPlaintextUTF8).
		WithXLIHeaders().
		Do(ctx, nil)
	return err
}

// AcceptInvitation accepts an inbound connection invitation.
func (c *Client) AcceptInvitation(ctx context.Context, id, secret string) error {
	return c.respondToInvitation(ctx, "accept", id, secret)
}

// RejectInvitation declines an inbound connection invitation.
func (c *Client) RejectInvitation(ctx context.Context, id, secret string) error {
	return c.respondToInvitation(ctx, "reject", id, secret)
}

// WithdrawInvitation withdraws an invitation this account previously sent.
func (c *Client) WithdrawInvitation(ctx context.Context, id string) error {
	return c.respondToInvitation(ctx, "withdraw", id, "")
}

// ListConnections returns the account's 1st-degree connections as raw JSON.
//
// LinkedIn's connections endpoint depends on a decoration id whose version is
// bumped regularly, so several candidates are tried in order and the first one
// that answers is returned.
func (c *Client) ListConnections(ctx context.Context, start, count int) ([]byte, error) {
	if c == nil {
		return nil, ErrClientIsNil
	}
	if count <= 0 {
		count = 50
	}
	type candidate struct {
		url    string
		params map[string]string
	}
	base := map[string]string{
		"start": strconv.Itoa(start),
		"count": strconv.Itoa(count),
	}
	withBase := func(extra map[string]string) map[string]string {
		out := make(map[string]string, len(base)+len(extra))
		for k, v := range base {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	candidates := []candidate{
		{
			url: "https://www.linkedin.com/voyager/api/relationships/dash/connections",
			params: withBase(map[string]string{
				"q":            "search",
				"sortType":     "RECENTLY_ADDED",
				"decorationId": "com.linkedin.voyager.dash.deco.web.mynetwork.ConnectionListWithProfile-13",
			}),
		},
		{
			url: "https://www.linkedin.com/voyager/api/relationships/dash/connections",
			params: withBase(map[string]string{
				"q":            "search",
				"sortType":     "RECENTLY_ADDED",
				"decorationId": "com.linkedin.voyager.dash.deco.web.mynetwork.ConnectionListWithProfile-12",
			}),
		},
		{
			url: "https://www.linkedin.com/voyager/api/relationships/dash/connections",
			params: withBase(map[string]string{
				"q":            "search",
				"sortType":     "RECENTLY_ADDED",
				"decorationId": "com.linkedin.voyager.dash.deco.web.mynetwork.ConnectionListWithProfile-14",
			}),
		},
		{
			url:    "https://www.linkedin.com/voyager/api/relationships/connections",
			params: withBase(nil),
		},
	}

	var lastErr error
	for _, cand := range candidates {
		req := c.newAuthedRequest(http.MethodGet, cand.url).
			WithCSRF().
			WithXLIHeaders()
		for k, v := range cand.params {
			req = req.WithQueryParam(k, v)
		}
		var raw json.RawMessage
		if _, err := req.Do(ctx, &raw); err != nil {
			lastErr = err
			continue
		}
		return raw, nil
	}
	return nil, lastErr
}
