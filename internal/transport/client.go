package transport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"

	"catchtable-sniper-mcp/internal/config"
)

// Response represents a completed HTTP response with its body fully read and closed.
type Response struct {
	StatusCode int
	Headers    fhttp.Header
	Body       []byte
}

// Client wraps tls-client and fhttp for TLS-fingerprinted, Keep-Alive HTTP/2 & HTTP/1.1 requests.
type Client struct {
	httpClient tls_client.HttpClient
}

// NewClient creates a new TLS-fingerprinted HTTP client using tls-client and fhttp.
func NewClient(cfg config.TLSConfig) (*Client, error) {
	profileName := strings.TrimSpace(cfg.ClientProfile)
	if profileName == "" {
		profileName = "safari_ios_18_0"
	}
	profile, ok := profiles.MappedTLSClients[profileName]
	if !ok {
		return nil, fmt.Errorf("unknown tls client_profile %q", profileName)
	}

	timeoutSec := max(cfg.TimeoutMS/1000, 1)
	opts := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(timeoutSec),
		tls_client.WithClientProfile(profile),
		tls_client.WithNotFollowRedirects(),
	}
	if cfg.InsecureSkipVerify {
		opts = append(opts, tls_client.WithInsecureSkipVerify())
	}

	client, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), opts...)
	if err != nil {
		return nil, fmt.Errorf("create tls client: %w", err)
	}
	return &Client{httpClient: client}, nil
}

// BuildRequest constructs a reusable fhttp.Request with ordered headers.
func BuildRequest(ctx context.Context, method, rawURL string, headers map[string]string, headerOrder []string, body []byte) (*fhttp.Request, error) {
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("new fhttp request: %w", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if len(headerOrder) > 0 {
		order := make([]string, len(headerOrder))
		for i, h := range headerOrder {
			order[i] = strings.ToLower(h)
		}
		req.Header[fhttp.HeaderOrderKey] = order
	}
	return req, nil
}

// Do executes a prepared or ad-hoc fhttp request, reads the full body, and closes it so the connection returns to the pool.
func (c *Client) Do(ctx context.Context, method, rawURL string, headers map[string]string, headerOrder []string, body []byte) (*Response, error) {
	req, err := BuildRequest(ctx, method, rawURL, headers, headerOrder, body)
	if err != nil {
		return nil, err
	}
	return c.DoRequest(req)
}

// DoRequest executes an already-built *fhttp.Request.
func (c *Client) DoRequest(req *fhttp.Request) (*Response, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, fmt.Errorf("read response body: %w", readErr)
	}
	return &Response{
		StatusCode: resp.StatusCode,
		Headers:    resp.Header,
		Body:       respBody,
	}, nil
}

// Prewarm sends a lightweight request to complete TCP/TLS handshake and drains the body to return the socket to the Keep-Alive pool.
func (c *Client) Prewarm(ctx context.Context, method, rawURL string, headers map[string]string, headerOrder []string) error {
	req, err := BuildRequest(ctx, method, rawURL, headers, headerOrder, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil
}
