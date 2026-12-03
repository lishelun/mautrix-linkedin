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
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

type createPostRequest struct {
	Text          string `json:"text"`
	Visibility    string `json:"visibility"`
	CommentsScope string `json:"comments_scope"`

	// ImagePath is read from the local filesystem (same host as the bridge).
	ImagePath string `json:"image_path"`
	// ImageBase64 is an alternative to ImagePath.
	ImageBase64 string `json:"image_base64"`

	// DelaySeconds inserts a human-like pause before publishing. Real usage is
	// never instantaneous, and bursts are an obvious automation signal.
	DelaySeconds int `json:"delay_seconds"`
}

func (lc *LinkedInConnector) PostCreatePost(w http.ResponseWriter, r *http.Request) {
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

	var req createPostRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		mautrix.MNotJSON.WithMessage("Failed to decode request body").Write(w)
		return
	}

	opts := linkedingo.CreatePostOptions{
		Text:          req.Text,
		Visibility:    linkedingo.PostVisibility(req.Visibility),
		CommentsScope: linkedingo.PostCommentScope(req.CommentsScope),
	}

	if req.ImagePath != "" || req.ImageBase64 != "" {
		var data []byte
		filename := "image.jpg"
		if req.ImagePath != "" {
			data, err = os.ReadFile(req.ImagePath)
			filename = filepath.Base(req.ImagePath)
		} else {
			data, err = base64.StdEncoding.DecodeString(req.ImageBase64)
		}
		if err != nil {
			mautrix.MInvalidParam.WithMessage("Failed to read image: %v", err).Write(w)
			return
		}
		opts.ImageData = data
		opts.ImageFilename = filename
		opts.ImageContentType = mimeTypeForFile(filename)
	}

	// Human-like pacing. Default 0 keeps the API honest in tests; callers doing
	// real operation should pass a delay between 15 and 120 seconds.
	if req.DelaySeconds > 0 {
		select {
		case <-time.After(time.Duration(req.DelaySeconds) * time.Second):
		case <-r.Context().Done():
			return
		}
	}

	urn, err := client.client.CreatePost(r.Context(), opts)
	if err != nil {
		lc.Bridge.Log.Warn().Err(err).Msg("Failed to create post")
		mautrix.MUnknown.WithMessage("Failed to create post: %v", err).Write(w)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"created": true,
		"urn":     urn.String(),
	})
}

func mimeTypeForFile(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

type probeMediaRequest struct {
	MediaUploadType string `json:"media_upload_type"`
	Filename        string `json:"filename"`
	FileSize        int    `json:"file_size"`
}

// PostProbeMediaUpload returns LinkedIn's raw response for a media upload
// request. Used to confirm field names for upload families that are not
// implemented yet; it never publishes anything.
func (lc *LinkedInConnector) PostProbeMediaUpload(w http.ResponseWriter, r *http.Request) {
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
	var req probeMediaRequest
	if err = json.NewDecoder(r.Body).Decode(&req); err != nil {
		mautrix.MNotJSON.WithMessage("Failed to decode request body").Write(w)
		return
	}
	if req.MediaUploadType == "" || req.FileSize <= 0 {
		mautrix.MInvalidParam.WithMessage("media_upload_type and file_size are required").Write(w)
		return
	}
	if req.Filename == "" {
		req.Filename = "probe.bin"
	}
	raw, err := client.client.ProbeMediaUpload(r.Context(), req.MediaUploadType, req.Filename, req.FileSize)
	if err != nil {
		mautrix.MUnknown.WithMessage("Probe failed: %v", err).Write(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}
