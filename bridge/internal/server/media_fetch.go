package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"muse-bridge/internal/domain"
)

// fetchMediaURL 让桥代 MCP 调用方下载一个媒体 URL。
//
// 这是 SSRF 面：桥在服务器上，调用方给什么 URL 它就去请求什么。
// 防护：只允许 http/https；域名解析出的每个 IP 都必须是公网地址
// （私网/回环/链路本地/组播一律拒绝），且直接拨解析出的 IP，
// 避免校验与连接之间 DNS 被换掉（rebinding）；重定向逐跳走同一套校验；
// 大小与时间都有上限。allowPrivate 只供测试用假服务器。
func fetchMediaURL(ctx context.Context, rawURL string, allowPrivate bool) (data []byte, mimeType, filename string, err error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", "", fmt.Errorf("media.url 必须是 http/https 地址")
	}
	if u.User != nil {
		return nil, "", "", fmt.Errorf("media.url 不能带账号密码")
	}

	transport := &http.Transport{
		DialContext:           safeDialContext(allowPrivate),
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableKeepAlives:     true,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   90 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("重定向次数过多")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("重定向到了非 http/https 地址")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", "", err
	}
	req.Header.Set("User-Agent", "muse-bridge media fetch")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", fmt.Errorf("下载 media.url 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", fmt.Errorf("下载 media.url 失败: HTTP %d", resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, domain.MaxUploadBytes+1))
	if err != nil {
		return nil, "", "", fmt.Errorf("下载 media.url 失败: %w", err)
	}
	if len(data) == 0 {
		return nil, "", "", fmt.Errorf("media.url 下载到的文件为空")
	}
	if int64(len(data)) > domain.MaxUploadBytes {
		return nil, "", "", fmt.Errorf("media.url 的文件超过 50MB 上限")
	}
	mimeType = strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	filename = path.Base(resp.Request.URL.Path)
	if filename == "." || filename == "/" {
		filename = ""
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if i := strings.Index(cd, "filename="); i >= 0 {
			name := strings.Trim(strings.TrimSpace(cd[i+len("filename="):]), `"`)
			if name != "" {
				filename = name
			}
		}
	}
	return data, mimeType, filename, nil
}

// safeDialContext 解析域名、校验 IP 公网性，然后直拨 IP。
// TLS 的 ServerName 由 Transport 按 URL 主机名设置，不受拨号地址影响。
func safeDialContext(allowPrivate bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		var ips []net.IP
		if ip := net.ParseIP(host); ip != nil {
			ips = []net.IP{ip}
		} else {
			resolved, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			ips = resolved
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("域名 %s 没有解析结果", host)
		}
		for _, ip := range ips {
			if !allowPrivate && !isPublicIP(ip) {
				return nil, fmt.Errorf("media.url 指向非公网地址，已拒绝")
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	// 100.64.0.0/10 运营商级 NAT、192.0.0.0/24、198.18.0.0/15 基准测试网段
	// 都不算公网，IsPrivate 不覆盖，单独挡。
	if ip4 := ip.To4(); ip4 != nil {
		switch {
		case ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127:
			return false
		case ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 0:
			return false
		case ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19):
			return false
		case ip4[0] == 0:
			return false
		}
	}
	return true
}
