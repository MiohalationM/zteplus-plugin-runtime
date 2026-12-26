package applet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type hostClient struct {
	baseURL   string
	notifyURL string
	token     string
	http      *http.Client
}

func newHostClientFromEnv() *hostClient {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("RPKG_HOST_API")), "/")
	notify := strings.TrimSpace(os.Getenv("RPKG_NOTIFY_URL"))
	token := strings.TrimSpace(os.Getenv("RPKG_HOST_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("RPKG_NOTIFY_TOKEN"))
	}
	if !isLoopbackHTTPURL(base) {
		base = ""
	}
	if !isLoopbackHTTPURL(notify) {
		notify = ""
	}
	return &hostClient{
		baseURL:   base,
		notifyURL: notify,
		token:     token,
		http: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				Proxy:             nil,
				DisableKeepAlives: true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func isLoopbackHTTPURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || strings.ToLower(u.Scheme) != "http" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}

func (c *hostClient) callJSON(ctx context.Context, method, fullURL string, reqBody any) (any, error) {
	if fullURL == "" || c.token == "" {
		return nil, errors.New("宿主能力桥未启用（缺少 RPKG_HOST_API / RPKG_HOST_TOKEN）")
	}
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("宿主接口返回 HTTP %d: %s", resp.StatusCode, msg)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{"ok": true}, nil
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		return string(data), nil
	}
	return out, nil
}

func (c *hostClient) GetPath(ctx context.Context, relPath string) (any, error) {
	if c.baseURL == "" {
		return nil, errors.New("宿主能力桥未启用（缺少 RPKG_HOST_API）")
	}
	return c.callJSON(ctx, http.MethodGet, c.baseURL+relPath, nil)
}

func (c *hostClient) Notify(ctx context.Context, title, body, level, event string) error {
	target := c.notifyURL
	if target == "" && c.baseURL != "" {
		target = c.baseURL + "/v1/notify"
	}
	if target == "" {
		return errors.New("宿主通知桥未启用（需在 manifest.host_api 声明 notify）")
	}
	if strings.TrimSpace(level) == "" {
		level = "info"
	}
	payload := map[string]string{
		"title": title,
		"body":  body,
		"level": level,
	}
	if strings.TrimSpace(event) != "" {
		payload["event"] = event
	}
	_, err := c.callJSON(ctx, http.MethodPost, target, payload)
	return err
}

func (c *hostClient) Summary(ctx context.Context, text string) error {
	if c.baseURL == "" {
		return errors.New("宿主能力桥未启用（需在 manifest.host_api 声明 summary:write）")
	}
	_, err := c.callJSON(ctx, http.MethodPost, c.baseURL+"/v1/summary", map[string]string{"text": text})
	return err
}
