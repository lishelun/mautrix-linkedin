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
	"encoding/json"
	"net/http"
	"strconv"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

// registerProvisioningRoutes mounts the endpoints this bridge adds on top of the
// generic provisioning API. It runs from Start, because the Matrix connector
// only creates its ProvisioningAPI during its own initialisation.
func (lc *LinkedInConnector) registerProvisioningRoutes() {
	mc, ok := lc.Bridge.Matrix.(*matrix.Connector)
	if !ok || mc.Provisioning == nil || mc.Provisioning.Router == nil {
		return
	}
	mc.Provisioning.Router.HandleFunc("POST /v3/send_invitation/{identifier}", lc.PostSendInvitation)
	mc.Provisioning.Router.HandleFunc("GET /v3/invitations/received", lc.GetReceivedInvitations)
	mc.Provisioning.Router.HandleFunc("GET /v3/invitations/sent", lc.GetSentInvitations)
	mc.Provisioning.Router.HandleFunc("POST /v3/invitations/{id}/accept", lc.PostAcceptInvitation)
	mc.Provisioning.Router.HandleFunc("POST /v3/invitations/{id}/reject", lc.PostRejectInvitation)
	mc.Provisioning.Router.HandleFunc("POST /v3/invitations/{id}/withdraw", lc.PostWithdrawInvitation)
	mc.Provisioning.Router.HandleFunc("GET /v3/connections", lc.GetConnections)
	mc.Provisioning.Router.HandleFunc("GET /v3/resolve_public_id/{publicID}", lc.GetResolvePublicID)
	mc.Provisioning.Router.HandleFunc("GET /v3/resolve_company/{slug}", lc.GetResolveCompany)
	mc.Provisioning.Router.HandleFunc("POST /v3/company_message/{mailboxID}", lc.PostCompanyMessage)
	mc.Provisioning.Router.HandleFunc("POST /v3/create_post", lc.PostCreatePost)
	mc.Provisioning.Router.HandleFunc("POST /v3/_probe/media_upload", lc.PostProbeMediaUpload)
}

type sendInvitationRequest struct {
	Note string `json:"note"`
}

// PostSendInvitation sends a LinkedIn connection request on behalf of the
// caller's login. Authentication is handled by the provisioning middleware, so
// the user is taken from the user_id query parameter.
//
// A successful response means the invitation was delivered. It does not mean a
// 1st-degree connection exists: LinkedIn requires the invitee to accept.
func (lc *LinkedInConnector) PostSendInvitation(w http.ResponseWriter, r *http.Request) {
	identifier := r.PathValue("identifier")
	if !lc.ValidateUserID(networkid.UserID(identifier)) {
		mautrix.MInvalidParam.WithMessage("Invalid LinkedIn user ID %q", identifier).Write(w)
		return
	}

	userID := id.UserID(r.URL.Query().Get("user_id"))
	user, err := lc.Bridge.GetUserByMXID(r.Context(), userID)
	if err != nil {
		mautrix.MUnknown.WithMessage("Failed to get user").Write(w)
		return
	}
	login := user.GetDefaultLogin()
	if login == nil {
		mautrix.MForbidden.WithMessage("User has no LinkedIn login").Write(w)
		return
	}
	client, ok := login.Client.(*LinkedInClient)
	if !ok || client.client == nil {
		mautrix.MForbidden.WithMessage("Login is not connected").Write(w)
		return
	}

	var req sendInvitationRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if len([]rune(req.Note)) > linkedingo.InvitationNoteMaxLength {
		mautrix.MInvalidParam.WithMessage("note exceeds %d characters", linkedingo.InvitationNoteMaxLength).Write(w)
		return
	}

	target := linkedingo.NewURN(identifier).AsFsdProfile()
	if err = client.client.SendInvitation(r.Context(), target, req.Note); err != nil {
		lc.Bridge.Log.Warn().Err(err).Str("target", target.String()).Msg("Failed to send invitation")
		mautrix.MUnknown.WithMessage("Failed to send invitation: %v", err).Write(w)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"sent":   true,
		"target": target.String(),
	})
}

// linkedInClientForRequest resolves the caller's connected LinkedIn client from
// the provisioning user_id query parameter.
func (lc *LinkedInConnector) linkedInClientForRequest(w http.ResponseWriter, r *http.Request) *LinkedInClient {
	userID := id.UserID(r.URL.Query().Get("user_id"))
	user, err := lc.Bridge.GetUserByMXID(r.Context(), userID)
	if err != nil {
		mautrix.MUnknown.WithMessage("Failed to get user").Write(w)
		return nil
	}
	login := user.GetDefaultLogin()
	if login == nil {
		mautrix.MForbidden.WithMessage("User has no LinkedIn login").Write(w)
		return nil
	}
	client, ok := login.Client.(*LinkedInClient)
	if !ok || client.client == nil {
		mautrix.MForbidden.WithMessage("Login is not connected").Write(w)
		return nil
	}
	return client
}

func writeRawJSON(w http.ResponseWriter, raw []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	_, _ = w.Write(raw)
}

func intQuery(r *http.Request, key string, def int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// GetReceivedInvitations lists pending inbound connection invitations.
func (lc *LinkedInConnector) GetReceivedInvitations(w http.ResponseWriter, r *http.Request) {
	client := lc.linkedInClientForRequest(w, r)
	if client == nil {
		return
	}
	raw, err := client.client.ListReceivedInvitations(r.Context(), intQuery(r, "start", 0), intQuery(r, "count", 50))
	if err != nil {
		mautrix.MUnknown.WithMessage("Failed to list invitations: %v", err).Write(w)
		return
	}
	writeRawJSON(w, raw)
}

// GetSentInvitations lists invitations this account has already sent.
func (lc *LinkedInConnector) GetSentInvitations(w http.ResponseWriter, r *http.Request) {
	client := lc.linkedInClientForRequest(w, r)
	if client == nil {
		return
	}
	raw, err := client.client.ListSentInvitations(r.Context(), intQuery(r, "start", 0), intQuery(r, "count", 50))
	if err != nil {
		mautrix.MUnknown.WithMessage("Failed to list sent invitations: %v", err).Write(w)
		return
	}
	writeRawJSON(w, raw)
}

type invitationActionRequest struct {
	Secret string `json:"secret"`
}

func (lc *LinkedInConnector) handleInvitationAction(w http.ResponseWriter, r *http.Request, action string) {
	client := lc.linkedInClientForRequest(w, r)
	if client == nil {
		return
	}
	id := r.PathValue("id")
	var req invitationActionRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	var err error
	switch action {
	case "accept":
		err = client.client.AcceptInvitation(r.Context(), id, req.Secret)
	case "reject":
		err = client.client.RejectInvitation(r.Context(), id, req.Secret)
	case "withdraw":
		err = client.client.WithdrawInvitation(r.Context(), id)
	default:
		err = nil
	}
	if err != nil {
		mautrix.MUnknown.WithMessage("Failed to %s invitation: %v", action, err).Write(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "action": action, "id": id})
}

func (lc *LinkedInConnector) PostAcceptInvitation(w http.ResponseWriter, r *http.Request) {
	lc.handleInvitationAction(w, r, "accept")
}

func (lc *LinkedInConnector) PostRejectInvitation(w http.ResponseWriter, r *http.Request) {
	lc.handleInvitationAction(w, r, "reject")
}

func (lc *LinkedInConnector) PostWithdrawInvitation(w http.ResponseWriter, r *http.Request) {
	lc.handleInvitationAction(w, r, "withdraw")
}

// GetConnections lists the account's 1st-degree connections.
func (lc *LinkedInConnector) GetConnections(w http.ResponseWriter, r *http.Request) {
	client := lc.linkedInClientForRequest(w, r)
	if client == nil {
		return
	}
	raw, err := client.client.ListConnections(r.Context(), intQuery(r, "start", 0), intQuery(r, "count", 50))
	if err != nil {
		mautrix.MUnknown.WithMessage("Failed to list connections: %v", err).Write(w)
		return
	}
	writeRawJSON(w, raw)
}

// PostCompanyMessage opens a conversation with a company page. The first
// message needs the page mailbox and a conversation topic; later replies go
// through the normal conversation path.
func (lc *LinkedInConnector) PostCompanyMessage(w http.ResponseWriter, r *http.Request) {
	client := lc.linkedInClientForRequest(w, r)
	if client == nil {
		return
	}
	var req struct {
		Text  string `json:"text"`
		Topic int    `json:"topic"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		mautrix.MBadJSON.WithMessage("Invalid request body").Write(w)
		return
	}
	resp, err := client.client.SendCompanyMessage(r.Context(), r.PathValue("mailboxID"), req.Topic, req.Text)
	if err != nil {
		mautrix.MUnknown.WithMessage("Failed to message company: %v", err).Write(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":              true,
		"message_id":      resp.Data.MessageID(),
		"conversation_id": resp.Data.ConversationURN.ID(),
	})
}

// GetResolveCompany maps a /company/<slug> page to a company entity urn.
func (lc *LinkedInConnector) GetResolveCompany(w http.ResponseWriter, r *http.Request) {
	client := lc.linkedInClientForRequest(w, r)
	if client == nil {
		return
	}
	slug := r.PathValue("slug")
	urn, mailboxID, err := client.client.ResolveCompany(r.Context(), slug)
	if err != nil {
		mautrix.MUnknown.WithMessage("Failed to resolve company %s: %v", slug, err).Write(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"slug":            slug,
		"urn":             urn.String(),
		"id":              urn.ID(),
		"page_mailbox_id": mailboxID,
		"page_mailbox_urn": func() string {
			if mailboxID == "" {
				return ""
			}
			return "urn:li:fsd_pageMailbox:" + mailboxID
		}(),
	})
}

// GetResolvePublicID maps a /in/<slug> public identifier to a member id, so an
// invitation can be sent from a profile URL instead of a numeric id.
func (lc *LinkedInConnector) GetResolvePublicID(w http.ResponseWriter, r *http.Request) {
	client := lc.linkedInClientForRequest(w, r)
	if client == nil {
		return
	}
	publicID := r.PathValue("publicID")
	memberID, err := client.client.ResolvePublicID(r.Context(), publicID)
	if err != nil {
		mautrix.MUnknown.WithMessage("Failed to resolve %s: %v", publicID, err).Write(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"public_id": publicID,
		"member_id": memberID,
		"urn":       "urn:li:fsd_profile:" + memberID,
	})
}
