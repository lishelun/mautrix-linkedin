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
	"time"
)

const (
	linkedInVoyagerContentCreationSharesURL   = "https://www.linkedin.com/voyager/api/contentcreation/normShares"
	linkedInVoyagerContentCreationArticlesURL = "https://www.linkedin.com/voyager/api/contentcreation/normArticles"

	// PostTextMaxLength is LinkedIn's cap on post commentary.
	PostTextMaxLength = 3000
)

// PostVisibility controls who can see a feed post.
type PostVisibility string

const (
	PostVisibilityAnyone      PostVisibility = "anyone"
	PostVisibilityConnections PostVisibility = "connections"
)

// PostCommentScope controls who can comment on a feed post.
type PostCommentScope string

const (
	PostCommentAll         PostCommentScope = "all"
	PostCommentConnections PostCommentScope = "connections"
	PostCommentNone        PostCommentScope = "none"
)

func (p PostCommentScope) apiValue() string {
	switch p {
	case PostCommentConnections:
		return "CONNECTIONS_ONLY"
	case PostCommentNone:
		return "NONE"
	default:
		return "ALL"
	}
}

type postCommentary struct {
	Text       string `json:"text"`
	Attributes []any  `json:"attributes"`
}

type postMedia struct {
	Category   string `json:"category"`
	MediaURN   string `json:"mediaUrn,omitempty"`
	TapTargets []any  `json:"tapTargets"`
}

type createSharePayload struct {
	VisibleToConnectionsOnly  bool           `json:"visibleToConnectionsOnly"`
	ExternalAudienceProviders []any          `json:"externalAudienceProviders"`
	CommentaryV2              postCommentary `json:"commentaryV2"`
	Origin                    string         `json:"origin"`
	AllowedCommentersScope    string         `json:"allowedCommentersScope"`
	PostState                 string         `json:"postState"`
	Media                     []postMedia    `json:"media"`
}

// CreatePostOptions describes a feed post.
//
// ImageData is uploaded through the feed image pipeline (IMAGE_SHARING) before
// the post is created; leave it nil for a text-only post.
type CreatePostOptions struct {
	Text          string
	Visibility    PostVisibility
	CommentsScope PostCommentScope

	ImageFilename    string
	ImageContentType string
	ImageData        []byte

	VideoFilename    string
	VideoContentType string
	VideoData        []byte
}

// CreatePost publishes a feed post and returns the created share URN.
func (c *Client) CreatePost(ctx context.Context, opts CreatePostOptions) (URN, error) {
	if c == nil {
		return URN{}, ErrClientIsNil
	}
	if len([]rune(opts.Text)) > PostTextMaxLength {
		return URN{}, fmt.Errorf("post text exceeds %d characters", PostTextMaxLength)
	}
	if len(opts.Text) == 0 && len(opts.ImageData) == 0 {
		return URN{}, errors.New("post needs text or an image")
	}

	var media []postMedia
	if len(opts.ImageData) > 0 {
		urn, err := c.UploadFeedImage(ctx, opts.ImageFilename, opts.ImageContentType, opts.ImageData)
		if err != nil {
			return URN{}, fmt.Errorf("upload image: %w", err)
		}
		media = append(media, postMedia{Category: "IMAGE", MediaURN: urn.String(), TapTargets: []any{}})
	}

	payload := createSharePayload{
		VisibleToConnectionsOnly:  opts.Visibility == PostVisibilityConnections,
		ExternalAudienceProviders: []any{},
		CommentaryV2:              postCommentary{Text: opts.Text, Attributes: []any{}},
		Origin:                    "FEED",
		AllowedCommentersScope:    opts.CommentsScope.apiValue(),
		PostState:                 "PUBLISHED",
		Media:                     media,
	}

	var resp struct {
		Data struct {
			Value struct {
				URN URN `json:"urn"`
			} `json:"value"`
		} `json:"data"`
	}
	_, err := c.newAuthedRequest(http.MethodPost, linkedInVoyagerContentCreationSharesURL).
		WithJSONPayload(payload).
		WithCSRF().
		WithContentType(contentTypeJSONPlaintextUTF8).
		WithXLIHeaders().
		// WithXLIHeaders defaults Referer to the messaging page; content creation
		// is issued from the feed, so override it.
		WithHeader("Referer", "https://www.linkedin.com/feed/").
		Do(ctx, &resp)
	if err != nil {
		return URN{}, err
	}
	return resp.Data.Value.URN, nil
}

type mediaUploadMetadataResponse struct {
	Data struct {
		Value struct {
			URN                 URN               `json:"urn"`
			MediaArtifactURN    string            `json:"mediaArtifactUrn"`
			SingleUploadURL     string            `json:"singleUploadUrl"`
			UploadURLs          []string          `json:"uploadUrls"`
			UploadToken         string            `json:"uploadToken"`
			PollingURL          string            `json:"pollingUrl"`
			SingleUploadHeaders map[string]string `json:"singleUploadHeaders"`
			Type                string            `json:"type"`
		} `json:"value"`
	} `json:"data"`
}

// UploadFeedVideo uploads a video for use in a feed post and waits for LinkedIn
// to finish processing it. Unlike images, videos go through a transcoding step
// that a post will not accept before it completes.
func (c *Client) UploadFeedVideo(ctx context.Context, filename, contentType string, data []byte) (URN, error) {
	if c == nil {
		return URN{}, ErrClientIsNil
	}
	if filename == "" {
		filename = "video.mp4"
	}
	if contentType == "" {
		contentType = "video/mp4"
	}
	meta, err := c.requestMediaUpload(ctx, "VIDEO_SHARING", filename, len(data))
	if err != nil {
		return URN{}, err
	}
	value := meta.Data.Value
	if value.SingleUploadURL == "" || value.URN.IsEmpty() {
		return URN{}, errors.New("LinkedIn did not return a video upload URL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, value.SingleUploadURL, bytes.NewReader(data))
	if err != nil {
		return URN{}, err
	}
	for k, v := range value.SingleUploadHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = int64(len(data))
	resp, err := c.http.Do(req)
	if err != nil {
		return URN{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return URN{}, fmt.Errorf("video upload failed: HTTP %d: %s", resp.StatusCode, string(body))
	}

	if value.PollingURL != "" {
		if err = c.waitForMediaProcessing(ctx, value.PollingURL); err != nil {
			return URN{}, err
		}
	}
	return value.URN, nil
}

// waitForMediaProcessing polls LinkedIn's processStatus endpoint until the
// uploaded asset is available, the context is cancelled, or the attempt budget
// runs out.
func (c *Client) waitForMediaProcessing(ctx context.Context, pollingURL string) error {
	const (
		// Video transcoding routinely exceeds a minute; a 500KB sample was still
		// processing after 60s. Give it 4 minutes before declaring failure.
		maxAttempts = 80
		interval    = 3 * time.Second
	)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		resp, err := c.http.Get(pollingURL)
		if err != nil {
			return err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode >= 300 {
			return fmt.Errorf("polling failed: HTTP %d: %s", resp.StatusCode, string(body))
		}
		var status struct {
			Status string `json:"status"`
			Value  struct {
				Status string `json:"status"`
			} `json:"value"`
		}
		_ = json.Unmarshal(body, &status)
		current := status.Status
		if current == "" {
			current = status.Value.Status
		}
		switch current {
		case "AVAILABLE", "PROCESSING_COMPLETE", "COMPLETE", "SUCCEEDED":
			return nil
		case "FAILED", "PROCESSING_FAILED", "ERROR":
			return fmt.Errorf("LinkedIn failed to process the video: %s", current)
		}
		select {
		case <-time.After(interval):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return errors.New("timed out waiting for LinkedIn to process the upload")
}

// requestMediaUpload asks LinkedIn for an upload target for the given media family.
func (c *Client) requestMediaUpload(ctx context.Context, uploadType, filename string, size int) (*mediaUploadMetadataResponse, error) {
	var resp mediaUploadMetadataResponse
	_, err := c.newAuthedRequest(http.MethodPost, linkedInVoyagerMediaUploadMetadataURL).
		WithQueryParam("action", "upload").
		WithJSONPayload(map[string]any{
			"mediaUploadType": uploadType,
			"fileSize":        size,
			"filename":        filename,
		}).
		WithCSRF().
		WithContentType(contentTypeJSONPlaintextUTF8).
		WithXLIHeaders().
		Do(ctx, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// UploadFeedImage uploads an image for use in a feed post and returns its URN.
// The flow is two steps: ask for an upload URL, then PUT the bytes to it.
func (c *Client) UploadFeedImage(ctx context.Context, filename, contentType string, data []byte) (URN, error) {
	if c == nil {
		return URN{}, ErrClientIsNil
	}
	if filename == "" {
		filename = "image.jpg"
	}
	if contentType == "" {
		contentType = "image/jpeg"
	}
	meta, err := c.requestMediaUpload(ctx, "IMAGE_SHARING", filename, len(data))
	if err != nil {
		return URN{}, err
	}
	value := meta.Data.Value
	if value.SingleUploadURL == "" || value.URN.IsEmpty() {
		return URN{}, errors.New("LinkedIn did not return an image upload URL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, value.SingleUploadURL, bytes.NewReader(data))
	if err != nil {
		return URN{}, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("media-type-family", "STILLIMAGE")
	resp, err := c.http.Do(req)
	if err != nil {
		return URN{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return URN{}, fmt.Errorf("image upload failed: HTTP %d: %s", resp.StatusCode, string(body))
	}
	return value.URN, nil
}

// CreateArticleDraft is a placeholder for the long-form article pipeline.
// LinkedIn publishes articles through a separate API (normArticles) whose body is
// a block-structured rich text document; that mapping is not implemented yet.
var ErrArticleNotImplemented = errors.New("article publishing is not implemented yet")

// ProbeMediaUpload asks LinkedIn for an upload target and returns the raw
// response body. It exists so field names for media families that are not
// implemented yet (video, article cover) can be confirmed against the live API
// without publishing anything.
func (c *Client) ProbeMediaUpload(ctx context.Context, uploadType, filename string, size int) ([]byte, error) {
	if c == nil {
		return nil, ErrClientIsNil
	}
	var raw json.RawMessage
	_, err := c.newAuthedRequest(http.MethodPost, linkedInVoyagerMediaUploadMetadataURL).
		WithQueryParam("action", "upload").
		WithJSONPayload(map[string]any{
			"mediaUploadType": uploadType,
			"fileSize":        size,
			"filename":        filename,
		}).
		WithCSRF().
		WithContentType(contentTypeJSONPlaintextUTF8).
		WithXLIHeaders().
		Do(ctx, &raw)
	if err != nil {
		return nil, err
	}
	return raw, nil
}
