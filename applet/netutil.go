package applet

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	defaultFetchTimeout  = 15 * time.Second
	maxFetchTimeout      = 60 * time.Second
	defaultFetchMaxBytes = 4 << 20
	maxFetchMaxBytes     = 8 << 20
	maxFetchRedirects    = 5
)

type fetchRequest struct {
	Method          string
	URL             string
	Headers         map[string]string
	Body            []byte
	Timeout         time.Duration
	MaxBytes        int64
	FollowRedirects bool
}

type fetchResponse struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

func newSafeHTTPClient(timeout time.Duration, followRedirects bool) *http.Client {
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	if timeout > maxFetchTimeout {
		timeout = maxFetchTimeout
	}
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   8 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
	if !followRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	} else {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxFetchRedirects {
				return errors.New("重定向次数超过限制")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return errors.New("仅支持 http / https 重定向")
			}
			return nil
		}
	}
	return client
}

func doFetch(ctx context.Context, fr fetchRequest) (fetchResponse, error) {
	rawURL := strings.TrimSpace(fr.URL)
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return fetchResponse{}, errors.New("无效的 URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fetchResponse{}, errors.New("仅支持 http:// 与 https://")
	}
	method := strings.ToUpper(strings.TrimSpace(fr.Method))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return fetchResponse{}, fmt.Errorf("不支持的 HTTP 方法 %q", method)
	}
	timeout := fr.Timeout
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	if timeout > maxFetchTimeout {
		timeout = maxFetchTimeout
	}
	maxBytes := fr.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultFetchMaxBytes
	}
	if maxBytes > maxFetchMaxBytes {
		maxBytes = maxFetchMaxBytes
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if len(fr.Body) > 0 {
		bodyReader = bytes.NewReader(fr.Body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, rawURL, bodyReader)
	if err != nil {
		return fetchResponse{}, err
	}
	req.Header.Set("User-Agent", "zteplus-runtime/"+Version)
	for k, v := range fr.Headers {
		k = strings.TrimSpace(k)
		if k != "" {
			req.Header.Set(k, v)
		}
	}

	client := newSafeHTTPClient(timeout, fr.FollowRedirects)
	resp, err := client.Do(req)
	if err != nil {
		return fetchResponse{}, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return fetchResponse{}, err
	}
	if int64(len(data)) > maxBytes {
		return fetchResponse{}, fmt.Errorf("响应体超过上限（%d 字节）", maxBytes)
	}
	hdrs := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		if len(vals) > 0 {
			hdrs[strings.ToLower(k)] = strings.Join(vals, ", ")
		}
	}
	return fetchResponse{
		Status:  resp.StatusCode,
		Headers: hdrs,
		Body:    data,
	}, nil
}

func lanPrefix(ip netip.Addr) (netip.Prefix, error) {
	if ip.Is4() && (ip.IsGlobalUnicast() || ip.IsLoopback()) {
		addrs, err := net.InterfaceAddrs()
		if err != nil {
			return netip.Prefix{}, err
		}
		for _, addr := range addrs {
			p, err := netip.ParsePrefix(addr.String())
			if err == nil && p.Addr() == ip && p.Bits() > 0 {
				return p.Masked(), nil
			}
		}
	}
	return netip.Prefix{}, errors.New("RPKG_LAN_IP 不是本机可用的 LAN IPv4 地址")
}
