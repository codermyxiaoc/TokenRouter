package repository

import (
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
)

const (
	upstreamGzipMinBodyBytes = 16 << 10
	upstreamGzipMaxBodyBytes = 64 << 20
	upstreamGzipConcurrency  = 4
)

// 控制同时占用的正文副本和压缩器数量。
var upstreamGzipSlots = make(chan struct{}, upstreamGzipConcurrency)

// 在出站传输层按目标和正文类型决定是否压缩。
type upstreamRequestGzipTransport struct {
	base     http.RoundTripper
	upstream *httpUpstreamService
}

func (t *upstreamRequestGzipTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(t.upstream.gzipUpstreamRequestBody(req))
}

// 复制客户端配置，保留原传输和重定向策略。
func (s *httpUpstreamService) httpClientWithGzip(client *http.Client) *http.Client {
	if client == nil || s.cfg == nil || len(s.cfg.Gateway.UpstreamGzipRequestHosts) == 0 {
		return client
	}
	if _, ok := client.Transport.(*upstreamRequestGzipTransport); ok {
		return client
	}
	clone := *client
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	clone.Transport = &upstreamRequestGzipTransport{base: base, upstream: s}
	return &clone
}

// 仅压缩可重放、大小合适且未编码的 JSON 正文。
func (s *httpUpstreamService) gzipUpstreamRequestBody(req *http.Request) *http.Request {
	if req == nil || req.URL == nil || req.Body == nil || req.GetBody == nil {
		return req
	}
	if req.ContentLength < upstreamGzipMinBodyBytes || req.ContentLength > upstreamGzipMaxBodyBytes {
		return req
	}
	if !upstreamGzipHostAllowed(req.URL.Hostname(), s.cfg.Gateway.UpstreamGzipRequestHosts) {
		return req
	}
	if !compressibleUpstreamJSON(req.Header) {
		return req
	}

	select {
	case upstreamGzipSlots <- struct{}{}:
	default:
		return req
	}
	defer func() { <-upstreamGzipSlots }()

	body, err := req.GetBody()
	if err != nil {
		return req
	}
	// 多读一个字节以识别不准确的长度声明。
	raw, err := io.ReadAll(io.LimitReader(body, req.ContentLength+1))
	_ = body.Close()
	if err != nil || int64(len(raw)) != req.ContentLength {
		return req
	}

	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return req
	}
	if _, err = zw.Write(raw); err != nil {
		return req
	}
	if err = zw.Close(); err != nil {
		return req
	}
	if buf.Len() >= len(raw)*9/10 {
		return req // not worth the CPU: forward the original JSON
	}

	out := req.Clone(req.Context())
	// 兼容保留原始大小写的请求头。
	for key := range out.Header {
		if strings.EqualFold(key, "Content-Length") || strings.EqualFold(key, "Content-Encoding") {
			delete(out.Header, key)
		}
	}
	out.Header.Set("Content-Encoding", "gzip")
	out.ContentLength = int64(buf.Len())
	out.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
	}
	out.Body = io.NopCloser(bytes.NewReader(buf.Bytes()))
	_ = req.Body.Close() // the HTTP client will own and close the replacement

	slog.Info("upstream_request_gzip_compressed",
		"host", req.URL.Host,
		"raw_bytes", len(raw),
		"wire_bytes", buf.Len(),
	)
	return out
}

// 精确主机及子域通配符匹配，通配符不包含根域。
func upstreamGzipHostAllowed(host string, patterns []string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	for _, pattern := range patterns {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		if pattern == "" {
			continue
		}
		if strings.HasPrefix(pattern, "*.") {
			if strings.HasSuffix(host, pattern[1:]) {
				return true
			}
			continue
		}
		if host == pattern {
			return true
		}
	}
	return false
}

// 排除对原始字节有约束或已经编码的请求。
func compressibleUpstreamJSON(headers http.Header) bool {
	var isJSON bool
	for name, values := range headers {
		switch strings.ToLower(name) {
		case "content-type":
			if len(values) != 1 || isJSON {
				return false
			}
			mediaType, _, err := mime.ParseMediaType(values[0])
			isJSON = err == nil && (mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"))
			if !isJSON {
				return false
			}
		case "content-encoding":
			for _, value := range values {
				if value != "" && !strings.EqualFold(strings.TrimSpace(value), "identity") {
					return false
				}
			}
		case "content-md5", "digest", "content-digest", "signature", "signature-input", "x-amz-content-sha256":
			return false // preserve the bytes used for an integrity check or signature
		case "authorization":
			for _, value := range values {
				if strings.HasPrefix(value, "AWS4-") {
					return false
				}
			}
		}
	}
	return isJSON
}
