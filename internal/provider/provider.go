package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"text/template"

	fhttp "github.com/bogdanfinn/fhttp"

	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/transport"
)

// Restaurant represents a CatchTable venue returned by SearchRestaurants.
type Restaurant struct {
	ShopID     string `json:"shop_id"`
	ShopName   string `json:"shop_name"`
	OpenPolicy string `json:"open_policy"`
}

// SessionStatus represents the authentication state of the configured cookie/session.
type SessionStatus struct {
	Authenticated bool   `json:"authenticated"`
	UserLabel     string `json:"user_label,omitempty"`
	MaskedCookie  string `json:"masked_cookie,omitempty"`
	HTTPStatus    int    `json:"http_status"`
}

// ProbeSpec describes the endpoint used for clock calibration and connection pre-warming.
type ProbeSpec struct {
	Method              string
	URL                 string
	Headers             map[string]string
	HeaderOrder         []string
	ServerTimeJSONField string
}

// HoldRequest holds parameters for a single reservation hold attempt.
type HoldRequest struct {
	Mode      string
	ShopID    string
	Date      string
	Time      string
	PartySize int
	TableType string
}

// PreparedHold contains a pre-rendered payload and headers for zero-allocation hot-path execution.
type PreparedHold struct {
	Mode          string
	RequestedTime string
	Method        string
	URL           string
	Headers       map[string]string
	HeaderOrder   []string
	Body          []byte
}

// HoldOutcome classifies the result of a hold attempt.
type HoldOutcome string

const (
	HoldOutcomeHeld           HoldOutcome = "HELD"
	HoldOutcomeNotOpenYet     HoldOutcome = "NOT_OPEN_YET"
	HoldOutcomeSoldOut        HoldOutcome = "SOLD_OUT"
	HoldOutcomeSessionExpired HoldOutcome = "SESSION_EXPIRED"
	HoldOutcomeBlocked        HoldOutcome = "BLOCKED"
	HoldOutcomeUnknownError   HoldOutcome = "ERROR"
)

// HoldResult holds the parsed response of a single hold attempt.
type HoldResult struct {
	Outcome        HoldOutcome
	HTTPStatus     int
	ResponseCode   string
	HoldID         string
	PaymentURL     string
	ExpiresAt      string
	ArrivalDeltaMS float64
	ErrorMessage   string
}

// CatchTableProvider abstracts all external API interactions via pluggable endpoint templates.
type CatchTableProvider interface {
	SearchRestaurants(ctx context.Context, query string) ([]Restaurant, error)
	ResolveShop(ctx context.Context, slugOrURL string) (Restaurant, error)
	CheckSession(ctx context.Context) (SessionStatus, error)
	ClockProbeSpec() ProbeSpec
	PrepareHoldRequest(req HoldRequest) (*PreparedHold, error)
	ExecutePreparedHold(ctx context.Context, prepared *PreparedHold) (HoldResult, error)
}

// TemplateProvider implements CatchTableProvider using configs/endpoints.yaml templates.
type TemplateProvider struct {
	ep            config.EndpointsConfig
	client        *transport.Client
	cookie        string
	authorization string
	deviceID      string
	holdTmpl      *template.Template
	holdModeTmpls map[string]*template.Template
	resolveTmpl   *template.Template
}

// NewTemplateProvider creates a YAML-driven provider adapter.
func NewTemplateProvider(ep config.EndpointsConfig, client *transport.Client, cookie string, extraAuth ...string) (*TemplateProvider, error) {
	tmpl, err := template.New("hold_body").Parse(ep.Endpoints.HoldSlot.BodyTemplate)
	if err != nil {
		return nil, fmt.Errorf("parse hold_slot.body_template: %w", err)
	}
	modeTmpls := make(map[string]*template.Template, len(ep.Endpoints.HoldModes))
	for modeName, spec := range ep.Endpoints.HoldModes {
		mt, mtErr := template.New("hold_mode_" + modeName).Parse(spec.BodyTemplate)
		if mtErr != nil {
			return nil, fmt.Errorf("parse hold_modes.%s.body_template: %w", modeName, mtErr)
		}
		modeTmpls[strings.ToLower(strings.TrimSpace(modeName))] = mt
	}
	var resolveTmpl *template.Template
	if strings.TrimSpace(ep.Endpoints.ResolveShop.PathTemplate) != "" {
		resolveTmpl, err = template.New("resolve_path").Parse(ep.Endpoints.ResolveShop.PathTemplate)
		if err != nil {
			return nil, fmt.Errorf("parse resolve_shop.path_template: %w", err)
		}
	}
	var authHeader, devID string
	if len(extraAuth) > 0 {
		authHeader = extraAuth[0]
	}
	if len(extraAuth) > 1 {
		devID = extraAuth[1]
	}
	return &TemplateProvider{
		ep:            ep,
		client:        client,
		cookie:        cookie,
		authorization: authHeader,
		deviceID:      devID,
		holdTmpl:      tmpl,
		holdModeTmpls: modeTmpls,
		resolveTmpl:   resolveTmpl,
	}, nil
}

func (p *TemplateProvider) holdSpecForMode(mode string) (config.HoldSlotEndpoint, *template.Template, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m != "" {
		if spec, ok := p.ep.Endpoints.HoldModes[m]; ok {
			return spec, p.holdModeTmpls[m], nil
		}
		if m != "dining" {
			return config.HoldSlotEndpoint{}, nil, fmt.Errorf("reservation mode %q is not configured in endpoints.yaml (hold_modes)", mode)
		}
	}
	return p.ep.Endpoints.HoldSlot, p.holdTmpl, nil
}

func (p *TemplateProvider) buildHeaders() map[string]string {
	h := make(map[string]string, len(p.ep.DefaultHeaders)+3)
	for k, v := range p.ep.DefaultHeaders {
		h[k] = v
	}
	if p.cookie != "" {
		h["cookie"] = p.cookie
	}
	if p.authorization != "" {
		h["authorization"] = p.authorization
	}
	if p.deviceID != "" {
		h["x-device-id"] = p.deviceID
	}
	return h
}

// ClockProbeSpec returns the endpoint metadata used for RTT calibration and pre-warming.
func (p *TemplateProvider) ClockProbeSpec() ProbeSpec {
	method := strings.ToUpper(strings.TrimSpace(p.ep.Endpoints.ClockProbe.Method))
	if method == "" {
		method = fhttp.MethodHead
	}
	return ProbeSpec{
		Method:              method,
		URL:                 p.ep.BaseURL + p.ep.Endpoints.ClockProbe.Path,
		Headers:             p.buildHeaders(),
		HeaderOrder:         p.ep.HeaderOrder,
		ServerTimeJSONField: p.ep.Endpoints.ClockProbe.ServerTimeJSONField,
	}
}

// SearchRestaurants queries the configured search endpoint.
func (p *TemplateProvider) SearchRestaurants(ctx context.Context, query string) ([]Restaurant, error) {
	spec := p.ep.Endpoints.SearchRestaurants
	method := strings.ToUpper(strings.TrimSpace(spec.Method))
	if method == "" {
		method = fhttp.MethodGet
	}

	u, err := url.Parse(p.ep.BaseURL + spec.Path)
	if err != nil {
		return nil, fmt.Errorf("parse search url: %w", err)
	}
	if spec.QueryParam != "" && query != "" {
		q := u.Query()
		q.Set(spec.QueryParam, query)
		u.RawQuery = q.Encode()
	}

	resp, err := p.client.Do(ctx, method, u.String(), p.buildHeaders(), p.ep.HeaderOrder, nil)
	if err != nil {
		return nil, fmt.Errorf("search request failed: %s", config.SanitizeText(err.Error(), p.cookie))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("search returned HTTP %d", resp.StatusCode)
	}

	var raw map[string]any
	if err := json.Unmarshal(resp.Body, &raw); err != nil {
		return nil, fmt.Errorf("decode search response: %w", err)
	}

	itemsAny, ok := lookupField(raw, spec.ItemsJSONField)
	if !ok || itemsAny == nil {
		return nil, nil
	}
	itemsSlice, ok := itemsAny.([]any)
	if !ok {
		return nil, fmt.Errorf("search field %q is not an array", spec.ItemsJSONField)
	}

	out := make([]Restaurant, 0, len(itemsSlice))
	for _, item := range itemsSlice {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, Restaurant{
			ShopID:     asString(obj[spec.ShopIDField]),
			ShopName:   asString(obj[spec.ShopNameField]),
			OpenPolicy: asString(obj[spec.OpenPolicyField]),
		})
	}
	return out, nil
}

// ResolveShop resolves a shop slug or CatchTable URL into internal shop_id and shop_name using resolve_shop config.
func (p *TemplateProvider) ResolveShop(ctx context.Context, slugOrURL string) (Restaurant, error) {
	if p.resolveTmpl == nil {
		return Restaurant{}, fmt.Errorf("resolve_shop endpoint is not configured")
	}
	slug := ExtractShopSlug(slugOrURL)
	if slug == "" {
		return Restaurant{}, fmt.Errorf("empty shop slug")
	}
	var pathBuf bytes.Buffer
	if err := p.resolveTmpl.Execute(&pathBuf, map[string]string{"ShopSlug": slug}); err != nil {
		return Restaurant{}, fmt.Errorf("render resolve_shop path: %w", err)
	}
	method := strings.ToUpper(strings.TrimSpace(p.ep.Endpoints.ResolveShop.Method))
	if method == "" {
		method = fhttp.MethodGet
	}
	resp, err := p.client.Do(ctx, method, p.ep.BaseURL+pathBuf.String(), p.buildHeaders(), p.ep.HeaderOrder, nil)
	if err != nil {
		return Restaurant{}, fmt.Errorf("resolve_shop request failed: %s", config.SanitizeText(err.Error(), p.cookie, p.authorization))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Restaurant{}, fmt.Errorf("resolve_shop returned HTTP %d", resp.StatusCode)
	}
	var raw map[string]any
	if err := json.Unmarshal(resp.Body, &raw); err != nil {
		return Restaurant{}, fmt.Errorf("decode resolve_shop response: %w", err)
	}
	idVal, _ := lookupField(raw, p.ep.Endpoints.ResolveShop.ShopIDField)
	nameVal, _ := lookupField(raw, p.ep.Endpoints.ResolveShop.ShopNameField)
	return Restaurant{
		ShopID:   asString(idVal),
		ShopName: asString(nameVal),
	}, nil
}

// ExtractShopSlug extracts the trailing shop slug from a CatchTable URL or returns the input trimmed.
func ExtractShopSlug(input string) string {
	s := strings.TrimSpace(input)
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if u, err := url.Parse(s); err == nil {
			parts := strings.Split(strings.Trim(u.Path, "/"), "/")
			if len(parts) > 0 {
				return parts[len(parts)-1]
			}
		}
	}
	return s
}

// CheckSession verifies that the configured CatchTable cookie/session is valid.
func (p *TemplateProvider) CheckSession(ctx context.Context) (SessionStatus, error) {
	spec := p.ep.Endpoints.CheckSession
	method := strings.ToUpper(strings.TrimSpace(spec.Method))
	if method == "" {
		method = fhttp.MethodGet
	}

	resp, err := p.client.Do(ctx, method, p.ep.BaseURL+spec.Path, p.buildHeaders(), p.ep.HeaderOrder, nil)
	if err != nil {
		return SessionStatus{
			Authenticated: false,
			MaskedCookie:  config.MaskSecret(p.cookie),
		}, fmt.Errorf("check_session request failed: %s", config.SanitizeText(err.Error(), p.cookie))
	}

	status := SessionStatus{
		MaskedCookie: config.MaskSecret(p.cookie),
		HTTPStatus:   resp.StatusCode,
	}
	if resp.StatusCode == fhttp.StatusUnauthorized || resp.StatusCode == fhttp.StatusForbidden {
		status.Authenticated = false
		return status, nil
	}

	var raw map[string]any
	if err := json.Unmarshal(resp.Body, &raw); err == nil {
		if spec.ValidJSONField == "" {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				status.Authenticated = true
			}
		} else if v, ok := lookupField(raw, spec.ValidJSONField); ok {
			if b, isBool := v.(bool); isBool {
				status.Authenticated = b
			}
		}
		if v, ok := lookupField(raw, spec.UserLabelJSONField); ok {
			status.UserLabel = asString(v)
		}
	} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		status.Authenticated = true
	}
	return status, nil
}

// PrepareHoldRequest pre-renders the request body and headers prior to the hot-path window.
func (p *TemplateProvider) PrepareHoldRequest(req HoldRequest) (*PreparedHold, error) {
	spec, tmpl, err := p.holdSpecForMode(req.Mode)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, req); err != nil {
		return nil, fmt.Errorf("render hold body_template: %w", err)
	}
	method := strings.ToUpper(strings.TrimSpace(spec.Method))
	if method == "" {
		method = fhttp.MethodPost
	}
	return &PreparedHold{
		Mode:          req.Mode,
		RequestedTime: req.Time,
		Method:        method,
		URL:           p.ep.BaseURL + spec.Path,
		Headers:       p.buildHeaders(),
		HeaderOrder:   p.ep.HeaderOrder,
		Body:          buf.Bytes(),
	}, nil
}

// ExecutePreparedHold fires a pre-built hold request and maps the response to a HoldResult.
func (p *TemplateProvider) ExecutePreparedHold(ctx context.Context, prepared *PreparedHold) (HoldResult, error) {
	resp, err := p.client.Do(ctx, prepared.Method, prepared.URL, prepared.Headers, prepared.HeaderOrder, prepared.Body)
	if err != nil {
		return HoldResult{
			Outcome:      HoldOutcomeUnknownError,
			ErrorMessage: config.SanitizeText(err.Error(), p.cookie),
		}, err
	}

	res := HoldResult{
		HTTPStatus: resp.StatusCode,
	}

	// Circuit breaker triggers on 429 or 403.
	if resp.StatusCode == fhttp.StatusTooManyRequests || resp.StatusCode == fhttp.StatusForbidden {
		res.Outcome = HoldOutcomeBlocked
		res.ResponseCode = fmt.Sprintf("HTTP_%d", resp.StatusCode)
		return res, nil
	}
	if resp.StatusCode == fhttp.StatusUnauthorized {
		res.Outcome = HoldOutcomeSessionExpired
		res.ResponseCode = "HTTP_401"
		return res, nil
	}

	var raw map[string]any
	if err := json.Unmarshal(resp.Body, &raw); err != nil {
		res.Outcome = HoldOutcomeUnknownError
		res.ErrorMessage = fmt.Sprintf("invalid json response (http %d)", resp.StatusCode)
		return res, nil
	}

	spec, _, specErr := p.holdSpecForMode(prepared.Mode)
	if specErr != nil {
		res.Outcome = HoldOutcomeUnknownError
		res.ErrorMessage = specErr.Error()
		return res, nil
	}
	if v, ok := lookupField(raw, spec.ResponseCodeJSONField); ok {
		res.ResponseCode = asString(v)
	}
	if v, ok := lookupField(raw, spec.HoldIDJSONField); ok {
		res.HoldID = asString(v)
	}
	if v, ok := lookupField(raw, spec.PaymentURLJSONField); ok {
		res.PaymentURL = asString(v)
	}
	if v, ok := lookupField(raw, spec.ExpiresAtJSONField); ok {
		res.ExpiresAt = asString(v)
	}
	if v, ok := raw["arrival_delta_ms"]; ok {
		if f, ok := v.(float64); ok {
			res.ArrivalDeltaMS = f
		}
	}

	switch {
	case slices.Contains(spec.StatusCodes.Held, res.ResponseCode):
		res.Outcome = HoldOutcomeHeld
	case resp.StatusCode >= 200 && resp.StatusCode < 300 && res.ResponseCode == "" && res.HoldID != "":
		res.Outcome = HoldOutcomeHeld
	case slices.Contains(spec.StatusCodes.NotOpenYet, res.ResponseCode):
		res.Outcome = HoldOutcomeNotOpenYet
	case slices.Contains(spec.StatusCodes.SoldOut, res.ResponseCode):
		res.Outcome = HoldOutcomeSoldOut
	case slices.Contains(spec.StatusCodes.SessionExpired, res.ResponseCode):
		res.Outcome = HoldOutcomeSessionExpired
	default:
		res.Outcome = HoldOutcomeUnknownError
		res.ErrorMessage = fmt.Sprintf("unmapped response code %q (http %d)", res.ResponseCode, resp.StatusCode)
	}
	return res, nil
}

func lookupField(m map[string]any, dottedPath string) (any, bool) {
	if dottedPath == "" {
		return nil, false
	}
	parts := strings.Split(dottedPath, ".")
	var cur any = m
	for _, part := range parts {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		val, exists := obj[part]
		if !exists {
			return nil, false
		}
		cur = val
	}
	return cur, true
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}
