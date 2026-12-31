// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package ghapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"
	"time"
)

// HookDelivery is one attempt to deliver an App webhook. A redelivery
// has its own ID but keeps the GUID of the original.
type HookDelivery struct {
	ID          int64     `json:"id"`
	GUID        string    `json:"guid"`
	DeliveredAt time.Time `json:"delivered_at"`
	StatusCode  int       `json:"status_code"`
	Event       string    `json:"event"`
	Action      string    `json:"action"`
}

// HookDeliveries returns one page of the App's webhook deliveries,
// newest first, and the cursor of the next page ("" on the last one).
func (c *Client) HookDeliveries(ctx context.Context, cursor string) ([]HookDelivery, string, error) {
	q := neturl.Values{"per_page": {"100"}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}

	resp, body, err := c.appRequest(ctx, http.MethodGet, "/app/hook/deliveries?"+q.Encode()) //nolint:bodyclose // appRequest reads and closes the body
	if err != nil {
		return nil, "", fmt.Errorf("list hook deliveries: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, "", newAPIError("list hook deliveries", resp.StatusCode, resp.Status, body)
	}

	var out []HookDelivery
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, "", fmt.Errorf("decode hook deliveries: %w", err)
	}

	return out, nextCursor(resp.Header.Get("Link")), nil
}

// RedeliverHook asks GitHub to send a delivery again. GitHub accepts
// the request and delivers asynchronously.
func (c *Client) RedeliverHook(ctx context.Context, id int64) error {
	resp, body, err := c.appRequest(ctx, http.MethodPost, fmt.Sprintf("/app/hook/deliveries/%d/attempts", id)) //nolint:bodyclose // appRequest reads and closes the body
	if err != nil {
		return fmt.Errorf("redeliver hook: %w", err)
	}

	if resp.StatusCode != http.StatusAccepted {
		return newAPIError("redeliver hook", resp.StatusCode, resp.Status, body)
	}

	return nil
}

// appRequest calls an endpoint that authenticates as the App itself
// rather than as an installation. The body is fully read.
func (c *Client) appRequest(ctx context.Context, method, path string) (*http.Response, []byte, error) {
	tok, err := c.AppJWT()
	if err != nil {
		return nil, nil, fmt.Errorf("app jwt: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, method, apiBase+path, nil)
	if err != nil {
		return nil, nil, err
	}

	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}

	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)

	return resp, body, err
}

// nextCursor pulls the cursor out of a Link header's rel="next" URL.
func nextCursor(link string) string {
	for part := range strings.SplitSeq(link, ",") {
		target, params, ok := strings.Cut(part, ">")
		if !ok || !strings.Contains(params, `rel="next"`) {
			continue
		}

		u, err := neturl.Parse(strings.TrimPrefix(strings.TrimSpace(target), "<"))
		if err != nil {
			return ""
		}

		return u.Query().Get("cursor")
	}

	return ""
}
