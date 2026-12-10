package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// ExportProfile returns the caller's profile document (GET /me/profile/export): the format
// header plus the requested sections — `profile`, `about`, `experience`. No sections means
// all three. The document is exactly what ImportProfile takes back.
func (c *Client) ExportProfile(ctx context.Context, sections []string) (json.RawMessage, error) {
	path := "/api/v1/me/profile/export"
	if len(sections) > 0 {
		path += "?" + url.Values{"sections": {strings.Join(sections, ",")}}.Encode()
	}
	env, err := c.do(ctx, http.MethodGet, path, nil)
	return env.Data, err
}

// ImportProfile loads a profile document, whole or any subset of its sections
// (POST /me/profile/import), and returns the server's report of what landed.
func (c *Client) ImportProfile(ctx context.Context, doc json.RawMessage) (json.RawMessage, error) {
	env, err := c.do(ctx, http.MethodPost, "/api/v1/me/profile/import", bytes.NewReader(doc))
	return env.Data, err
}
