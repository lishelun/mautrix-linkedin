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
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

// SendCompanyMessage opens (or continues) a conversation with a company page.
//
// Companies are not profiles: the first message has no conversationUrn and
// instead carries the page mailbox plus a conversation topic, which the page
// owner configures (e.g. "Service request", "Request a demo"). Once the
// conversation exists, replies go through the normal SendMessage path with the
// returned conversationUrn.
//
// topicID identifies the entry in that page's topic list. The values are
// global, not per-company: 1 = Service request, 2 = Request a demo,
// 3 = Support, 6 = Careers, 7 = Other (4 and 5 are retired).
//
// Status: NOT VERIFIED. Every attempt with a captured-identical payload and
// headers came back as a bare HTTP 400 ({"status":400}), so the server rejects
// something not visible in the request — likely a page-context requirement.
// Kept for reference; the working path is to open the conversation once in a
// browser, after which ordinary SendMessage handles it.
func (c *Client) SendCompanyMessage(ctx context.Context, pageMailboxID string, topicID int, text string) (*MessageSentResponse, error) {
	if c == nil {
		return nil, ErrClientIsNil
	}
	if pageMailboxID == "" {
		return nil, fmt.Errorf("page mailbox id is required")
	}
	if topicID <= 0 {
		return nil, fmt.Errorf("conversation topic is required")
	}

	// trackingId is opaque binary in the web client's request, not a UUID string.
	trackingBytes := make([]byte, 16)
	_, _ = rand.Read(trackingBytes)

	payload := map[string]any{
		"message": map[string]any{
			"body": map[string]any{
				"attributes": []any{},
				"text":       text,
			},
			"originToken":         uuid.NewString(),
			"renderContentUnions": []any{},
		},
		"mailboxUrn":                   "urn:li:fsd_profile:" + c.userEntityURN.ID(),
		"trackingId":                   string(trackingBytes),
		"dedupeByClientGeneratedToken": false,
		"hostRecipientUrns":            []string{"urn:li:fsd_pageMailbox:" + pageMailboxID},
		"hostMessageCreateContent": map[string]any{
			"com.linkedin.voyager.dash.messaging.MessageCreateContent": map[string]any{
				"messageCreateContentUnion": map[string]any{
					"pagesMessaging": map[string]any{
						"pageMailboxConversationTopicUrn": fmt.Sprintf("urn:li:fsd_pageMailboxConversationTopic:%d", topicID),
					},
				},
			},
		},
	}

	httpResp, err := c.newAuthedRequest(http.MethodPost, linkedInVoyagerMessagingDashMessengerMessagesURL).
		WithQueryParam("action", "createMessage").
		WithJSONPayload(payload).
		WithContentType(contentTypeJSONPlaintextUTF8).
		WithCSRF().
		WithXLIHeaders().
		// Company conversations are created from the company page, not the
		// messaging view; the page instance has to say so or the server rejects
		// the request with a bare 400.
		WithHeader("x-li-page-instance", "urn:li:page:d_flagship3_company;"+uuid.NewString()).
		DoRaw(ctx)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()
	if dumped, dumpErr := json.Marshal(payload); dumpErr == nil {
		zerolog.Ctx(ctx).Debug().
			Str("payload", string(dumped)).
			Msg("Company message payload")
	}
	raw, _ := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
	if httpResp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", httpResp.StatusCode, string(raw))
	}
	var out MessageSentResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &out, nil
}
