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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"

	"github.com/rs/zerolog"
)

// profileURNPattern matches the member identifier used inside
// urn:li:fsd_profile:... (the ACoAA... form), which is what invitations and
// messages expect.
var profileURNPattern = regexp.MustCompile(`ACoAA[A-Za-z0-9_-]{5,}`)

var vanityNamePattern = regexp.MustCompile(`/in/([^/?#]+)`)
var companySlugPattern = regexp.MustCompile(`/company/([^/?#]+)`)
var pageMailboxPattern = regexp.MustCompile(`urn:li:fsd_pageMailbox:(\d+)`)

// ParseCompanySlug extracts the slug from a /company/<slug> URL, or accepts a
// bare slug. Company pages are a different entity from member profiles.
func ParseCompanySlug(input string) string {
	if match := companySlugPattern.FindStringSubmatch(input); len(match) == 2 {
		return match[1]
	}
	return input
}

// ResolveCompanySlug maps a /company/<slug> page to its company entity URN.
func (c *Client) ResolveCompanySlug(ctx context.Context, input string) (URN, error) {
	urn, _, err := c.ResolveCompany(ctx, input)
	return urn, err
}

// ResolveCompany maps a /company/<slug> page to its company urn, also returning
// the page mailbox id when LinkedIn exposes one (needed to open a conversation
// with the company).
func (c *Client) ResolveCompany(ctx context.Context, input string) (URN, string, error) {
	if c == nil {
		return URN{}, "", ErrClientIsNil
	}
	slug := ParseCompanySlug(input)
	if slug == "" {
		return URN{}, "", fmt.Errorf("company slug is empty")
	}

	httpResp, err := c.newAuthedRequest(http.MethodGet, "https://www.linkedin.com/voyager/api/organization/companies").
		WithQueryParam("q", "universalName").
		WithQueryParam("universalName", slug).
		WithCSRF().
		WithXLIHeaders().
		DoRaw(ctx)
	if err != nil {
		return URN{}, "", err
	}
	defer httpResp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 2<<20))

	var parsed struct {
		Elements []struct {
			EntityURN string `json:"entityUrn"`
			URN       string `json:"urn"`
			Name      string `json:"name"`
		} `json:"elements"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return URN{}, "", err
	}
	zerolog.Ctx(ctx).Debug().
		Str("company_raw", string(body)).
		Msg("Company lookup response")

	var companyURN URN
	for _, el := range parsed.Elements {
		for _, candidate := range []string{el.EntityURN, el.URN} {
			if u := NewURN(candidate); u.ID() != "" {
				companyURN = u
				break
			}
		}
		if companyURN.ID() != "" {
			break
		}
	}
	if companyURN.ID() == "" {
		return URN{}, "", fmt.Errorf("no company found for %q", slug)
	}

	// The page mailbox id appears in the company response when the page has
	// messaging enabled; otherwise fall back to scraping the page HTML.
	mailboxID := ""
	if match := pageMailboxPattern.FindStringSubmatch(string(body)); len(match) == 2 {
		mailboxID = match[1]
	}
	if mailboxID == "" {
		pageURL := "https://www.linkedin.com/company/" + url.PathEscape(slug) + "/"
		pageResp, pageErr := c.newAuthedRequest(http.MethodGet, pageURL).WithCSRF().WithXLIHeaders().DoRaw(ctx)
		if pageErr == nil {
			defer pageResp.Body.Close()
			pageBody, _ := io.ReadAll(io.LimitReader(pageResp.Body, 4<<20))
			if match := pageMailboxPattern.FindStringSubmatch(string(pageBody)); len(match) == 2 {
				mailboxID = match[1]
			}
		}
	}
	return companyURN, mailboxID, nil
}

// ParsePublicID extracts the public identifier from a profile URL or accepts a
// bare identifier. Both "https://www.linkedin.com/in/foo/" and "foo" yield
// "foo".
func ParsePublicID(input string) string {
	if match := vanityNamePattern.FindStringSubmatch(input); len(match) == 2 {
		return match[1]
	}
	return input
}

// ResolvePublicID maps a /in/<slug> public identifier to a member id — the
// ACoAA... part of urn:li:fsd_profile:... that invitations and messages use.
//
// Three paths are attempted in order of reliability: the dash vanity-name
// lookup, the legacy profile view, and finally scraping the public page (whose
// HTML embeds the identifier). All run through the authenticated client, so the
// request carries a real session and is not treated as anonymous.
func (c *Client) ResolvePublicID(ctx context.Context, input string) (string, error) {
	if c == nil {
		return "", ErrClientIsNil
	}
	publicID := ParsePublicID(input)
	if publicID == "" {
		return "", fmt.Errorf("public identifier is empty")
	}

	// 1) dash vanity-name lookup
	var vanity struct {
		Elements []struct {
			EntityURN string `json:"entityUrn"`
			URN       string `json:"urn"`
		} `json:"elements"`
	}
	if _, err := c.newAuthedRequest(http.MethodGet, "https://www.linkedin.com/voyager/api/identity/dash/profiles").
		WithQueryParam("q", "vanityName").
		WithQueryParam("vanityName", publicID).
		WithCSRF().
		WithXLIHeaders().
		Do(ctx, &vanity); err == nil {
		for _, el := range vanity.Elements {
			for _, candidate := range []string{el.EntityURN, el.URN} {
				if id := NewURN(candidate).ID(); profileURNPattern.MatchString(id) {
					return id, nil
				}
			}
		}
	}

	// 2) legacy profile view
	var view struct {
		Profile struct {
			EntityURN     string `json:"entityUrn"`
			DashEntityURN string `json:"dashEntityUrn"`
		} `json:"profile"`
	}
	apiURL := "https://www.linkedin.com/voyager/api/identity/profiles/" + url.PathEscape(publicID) + "/profileView"
	if _, err := c.newAuthedRequest(http.MethodGet, apiURL).
		WithCSRF().
		WithXLIHeaders().
		Do(ctx, &view); err == nil {
		for _, urn := range []string{view.Profile.DashEntityURN, view.Profile.EntityURN} {
			if id := NewURN(urn).ID(); profileURNPattern.MatchString(id) {
				return id, nil
			}
		}
	}

	// 3) scrape the public page
	pageURL := "https://www.linkedin.com/in/" + url.PathEscape(publicID) + "/"
	resp, err := c.newAuthedRequest(http.MethodGet, pageURL).
		WithCSRF().
		WithXLIHeaders().
		DoRaw(ctx)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if id := profileURNPattern.FindString(string(body)); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("could not resolve a member id for %q", publicID)
}

// ResolveIdentifierToURN returns the fsd_profile URN for a member id.
func ResolveIdentifierToURN(memberID string) URN {
	return NewURN(memberID).WithPrefix("urn:li:fsd_profile")
}
