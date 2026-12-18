package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"text/template"

	fhttp "github.com/bogdanfinn/fhttp"

	"catchtable-sniper-mcp/internal/captcha"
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

// ConfirmRequest holds parameters for optional post-hold confirmation (e.g. 0-deposit).
type ConfirmRequest struct {
	Mode      string
	ShopID    string
	Date      string
	Time      string
	PartySize int
	TableType string
	HoldID    string
	Extra     map[string]string
}

// ConfirmResult captures the outcome of ConfirmHold.
type ConfirmResult struct {
	Skipped       bool
	Confirmed     bool
	ReservationID string
	HTTPStatus    int
	ErrorMessage  string
}

// PreparedHold contains a pre-rendered payload and headers for zero-allocation hot-path execution.
type PreparedHold struct {
	Mode          string
	ShopID        string
	Date          string
	PartySize     int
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
	TableSeqsJSON  string
	PaymentURL     string
	ExpiresAt      string
	Resp2          string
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
	ConfirmHold(ctx context.Context, req ConfirmRequest) (ConfirmResult, error)
}

// TemplateProvider implements CatchTableProvider using configs/endpoints.yaml templates.
type TemplateProvider struct {
	ep             config.EndpointsConfig
	client         *transport.Client
	cookieMu       sync.RWMutex
	cookie         string
	authorization  string
	deviceID       string
	captcha        captcha.Solver
	holdTmpl       *template.Template
	holdModeTmpls  map[string]*template.Template
	preConfirmTmpl *template.Template
	confirmTmpl    *template.Template
	resolveTmpl    *template.Template
}

// SetCaptchaSolver attaches an anti-bot solver used when Cloudflare returns a
// `cf-mitigated: challenge` response.
func (p *TemplateProvider) SetCaptchaSolver(solver captcha.Solver) {
	p.captcha = solver
}

// RefreshCaptcha runs the configured solver and merges the fresh browser cookies
// into the provider's session cookie header.
func (p *TemplateProvider) RefreshCaptcha(ctx context.Context) (captcha.Result, error) {
	if p.captcha == nil {
		return captcha.Result{}, fmt.Errorf("captcha solver is not configured")
	}
	res, err := p.captcha.Solve(ctx)
	if err != nil {
		return res, err
	}
	p.cookieMu.Lock()
	p.cookie = captcha.MergeCookieHeader(p.cookie, res.CookieHeader)
	merged := p.cookie
	p.cookieMu.Unlock()
	res.CookieHeader = merged
	res.CookieCount = len(captcha.ParseCookieHeader(merged))
	return res, nil
}

// NewTemplateProvider creates a YAML-driven provider adapter.
func NewTemplateProvider(ep config.EndpointsConfig, client *transport.Client, cookie string, extraAuth ...string) (*TemplateProvider, error) {
	funcMap := template.FuncMap{
		"hhmm": func(s string) string {
			return strings.ReplaceAll(strings.TrimSpace(s), ":", "")
		},
	}
	tmpl, err := template.New("hold_body").Funcs(funcMap).Parse(ep.Endpoints.HoldSlot.BodyTemplate)
	if err != nil {
		return nil, fmt.Errorf("parse hold_slot.body_template: %w", err)
	}
	modeTmpls := make(map[string]*template.Template, len(ep.Endpoints.HoldModes))
	for modeName, spec := range ep.Endpoints.HoldModes {
		mt, mtErr := template.New("hold_mode_" + modeName).Funcs(funcMap).Parse(spec.BodyTemplate)
		if mtErr != nil {
			return nil, fmt.Errorf("parse hold_modes.%s.body_template: %w", modeName, mtErr)
		}
		modeTmpls[strings.ToLower(strings.TrimSpace(modeName))] = mt
	}
	var preConfirmTmpl *template.Template
	if ep.Endpoints.ConfirmSlot.Enabled && ep.Endpoints.ConfirmSlot.PreConfirm.Enabled &&
		strings.TrimSpace(ep.Endpoints.ConfirmSlot.PreConfirm.BodyTemplate) != "" {
		preConfirmTmpl, err = template.New("pre_confirm_body").Funcs(funcMap).Parse(ep.Endpoints.ConfirmSlot.PreConfirm.BodyTemplate)
		if err != nil {
			return nil, fmt.Errorf("parse confirm_slot.pre_confirm.body_template: %w", err)
		}
	}
	var confirmTmpl *template.Template
	if ep.Endpoints.ConfirmSlot.Enabled && strings.TrimSpace(ep.Endpoints.ConfirmSlot.BodyTemplate) != "" {
		confirmTmpl, err = template.New("confirm_body").Funcs(funcMap).Parse(ep.Endpoints.ConfirmSlot.BodyTemplate)
		if err != nil {
			return nil, fmt.Errorf("parse confirm_slot.body_template: %w", err)
		}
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
		ep:             ep,
		client:         client,
		cookie:         cookie,
		authorization:  authHeader,
		deviceID:       devID,
		holdTmpl:       tmpl,
		holdModeTmpls:  modeTmpls,
		preConfirmTmpl: preConfirmTmpl,
		confirmTmpl:    confirmTmpl,
		resolveTmpl:    resolveTmpl,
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

func (p *TemplateProvider) cookieValue() string {
	p.cookieMu.RLock()
	defer p.cookieMu.RUnlock()
	return p.cookie
}

func (p *TemplateProvider) buildHeaders() map[string]string {
	h := make(map[string]string, len(p.ep.DefaultHeaders)+3)
	for k, v := range p.ep.DefaultHeaders {
		h[k] = v
	}
	if cookie := p.cookieValue(); cookie != "" {
		h["cookie"] = cookie
	}
	if p.authorization != "" {
		h["authorization"] = p.authorization
	}
	if p.deviceID != "" {
		h["x-device-id"] = p.deviceID
	}
	return h
}

// doRequest sends a request and transparently retries once after solving a
// Cloudflare Turnstile challenge.
func (p *TemplateProvider) doRequest(ctx context.Context, method, rawURL string, headers map[string]string, headerOrder []string, body []byte) (*transport.Response, error) {
	resp, err := p.client.Do(ctx, method, rawURL, headers, headerOrder, body)
	if err != nil || resp == nil {
		return resp, err
	}
	if !isCloudflareChallenge(resp) || p.captcha == nil {
		return resp, nil
	}
	if _, solveErr := p.RefreshCaptcha(ctx); solveErr != nil {
		return resp, nil
	}
	retryHeaders := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		retryHeaders[k] = v
	}
	if cookie := p.cookieValue(); cookie != "" {
		retryHeaders["cookie"] = cookie
	}
	return p.client.Do(ctx, method, rawURL, retryHeaders, headerOrder, body)
}

func isCloudflareChallenge(resp *transport.Response) bool {
	if resp == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(resp.Headers.Get("cf-mitigated")), "challenge") {
		return true
	}
	if resp.StatusCode == fhttp.StatusForbidden || resp.StatusCode == 503 {
		lowerBody := strings.ToLower(string(resp.Body))
		if strings.Contains(lowerBody, "cf_chl_opt") || strings.Contains(lowerBody, "just a moment") || strings.Contains(lowerBody, "challenge-platform") {
			return true
		}
	}
	return false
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

	resp, err := p.doRequest(ctx, method, u.String(), p.buildHeaders(), p.ep.HeaderOrder, nil)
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
	resp, err := p.doRequest(ctx, method, p.ep.BaseURL+pathBuf.String(), p.buildHeaders(), p.ep.HeaderOrder, nil)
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

	resp, err := p.doRequest(ctx, method, p.ep.BaseURL+spec.Path, p.buildHeaders(), p.ep.HeaderOrder, nil)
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
		ShopID:        req.ShopID,
		Date:          req.Date,
		PartySize:     req.PartySize,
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
	resp, err := p.doRequest(ctx, prepared.Method, prepared.URL, prepared.Headers, prepared.HeaderOrder, prepared.Body)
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
	if v, ok := raw["tableSeqList"]; ok && v != nil {
		if encoded, err := json.Marshal(v); err == nil {
			res.TableSeqsJSON = string(encoded)
		}
	}
	if spec.Resp2JSONField != "" {
		if v, ok := lookupField(raw, spec.Resp2JSONField); ok {
			res.Resp2 = asString(v)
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

	if res.Outcome == HoldOutcomeHeld && res.PaymentURL == "" && strings.TrimSpace(spec.PaymentURLTemplate) != "" {
		if urlTmpl, tErr := template.New("pay_url").Funcs(template.FuncMap{
			"hhmm": func(s string) string { return strings.ReplaceAll(strings.TrimSpace(s), ":", "") },
		}).Parse(spec.PaymentURLTemplate); tErr == nil {
			var urlBuf bytes.Buffer
			if execErr := urlTmpl.Execute(&urlBuf, map[string]any{
				"ShopID":    prepared.ShopID,
				"Date":      prepared.Date,
				"Time":      prepared.RequestedTime,
				"PartySize": prepared.PartySize,
				"HoldID":    res.HoldID,
			}); execErr == nil {
				res.PaymentURL = strings.TrimSpace(urlBuf.String())
			}
		}
	}
	return res, nil
}

// ConfirmHold optionally finalizes a held reservation when confirm_slot.enabled is true.
// Supports an optional pre_confirm step (e.g. form/token fetch) whose extracted fields feed into confirm_slot.
func (p *TemplateProvider) ConfirmHold(ctx context.Context, req ConfirmRequest) (ConfirmResult, error) {
	spec := p.ep.Endpoints.ConfirmSlot
	if !spec.Enabled || strings.TrimSpace(spec.Path) == "" {
		return ConfirmResult{Skipped: true}, nil
	}
	if req.Extra == nil {
		req.Extra = make(map[string]string)
	}
	if _, ok := req.Extra["resp2"]; !ok {
		req.Extra["resp2"] = ""
	}
	if _, ok := req.Extra["table_seqs"]; !ok {
		req.Extra["table_seqs"] = "[]"
	}

	if spec.PreConfirm.Enabled && strings.TrimSpace(spec.PreConfirm.Path) != "" {
		var preBody []byte
		if p.preConfirmTmpl != nil {
			var preBuf bytes.Buffer
			if err := p.preConfirmTmpl.Execute(&preBuf, req); err != nil {
				return ConfirmResult{ErrorMessage: err.Error()}, fmt.Errorf("render pre_confirm body_template: %w", err)
			}
			preBody = preBuf.Bytes()
		}
		preMethod := strings.ToUpper(strings.TrimSpace(spec.PreConfirm.Method))
		if preMethod == "" {
			preMethod = fhttp.MethodPost
		}
		preResp, err := p.doRequest(ctx, preMethod, p.ep.BaseURL+spec.PreConfirm.Path, p.buildHeaders(), p.ep.HeaderOrder, preBody)
		if err != nil {
			return ConfirmResult{ErrorMessage: config.SanitizeText(err.Error(), p.cookie, p.authorization)}, err
		}
		if preResp.StatusCode < 200 || preResp.StatusCode >= 300 {
			return ConfirmResult{
				HTTPStatus:   preResp.StatusCode,
				ErrorMessage: fmt.Sprintf("pre_confirm returned HTTP %d", preResp.StatusCode),
			}, nil
		}
		if len(spec.PreConfirm.ExtractFields) > 0 || spec.PreConfirm.PrecautionJSONField != "" {
			var preRaw map[string]any
			if err := json.Unmarshal(preResp.Body, &preRaw); err == nil {
				for varName, jsonPath := range spec.PreConfirm.ExtractFields {
					if v, ok := lookupField(preRaw, jsonPath); ok {
						if s, isStr := v.(string); isStr {
							req.Extra[varName] = s
						} else if encoded, mErr := json.Marshal(v); mErr == nil {
							req.Extra[varName] = string(encoded)
						}
					}
				}
				if spec.PreConfirm.PrecautionJSONField != "" {
					req.Extra["precaution_answers"] = buildPrecautionAnswers(preRaw, spec.PreConfirm.PrecautionJSONField)
				}
			}
		}
	}

	var body []byte
	if p.confirmTmpl != nil {
		var buf bytes.Buffer
		if err := p.confirmTmpl.Execute(&buf, req); err != nil {
			return ConfirmResult{ErrorMessage: err.Error()}, fmt.Errorf("render confirm_slot body_template: %w", err)
		}
		body = buf.Bytes()
	}
	method := strings.ToUpper(strings.TrimSpace(spec.Method))
	if method == "" {
		method = fhttp.MethodPost
	}
	resp, err := p.doRequest(ctx, method, p.ep.BaseURL+spec.Path, p.buildHeaders(), p.ep.HeaderOrder, body)
	if err != nil {
		return ConfirmResult{ErrorMessage: config.SanitizeText(err.Error(), p.cookie, p.authorization)}, err
	}
	res := ConfirmResult{HTTPStatus: resp.StatusCode}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res.ErrorMessage = fmt.Sprintf("confirm_slot returned HTTP %d", resp.StatusCode)
		return res, nil
	}
	res.Confirmed = true
	if spec.ReservationIDJSONField != "" {
		var raw map[string]any
		if json.Unmarshal(resp.Body, &raw) == nil {
			if v, ok := lookupField(raw, spec.ReservationIDJSONField); ok {
				res.ReservationID = asString(v)
			}
		}
	}
	return res, nil
}

func buildPrecautionAnswers(raw map[string]any, dottedPath string) string {
	val, ok := lookupField(raw, dottedPath)
	if !ok || val == nil {
		return "[]"
	}
	prec, ok := val.(map[string]any)
	if !ok {
		return "[]"
	}
	precSeq := prec["precautionSeq"]
	groups, ok := prec["groups"].([]any)
	if !ok {
		return "[]"
	}
	var answers []map[string]any
	for _, g := range groups {
		grp, ok := g.(map[string]any)
		if !ok {
			continue
		}
		items, ok := grp["items"].([]any)
		if !ok {
			continue
		}
		for _, it := range items {
			item, ok := it.(map[string]any)
			if !ok {
				continue
			}
			answers = append(answers, map[string]any{
				"precautionSeq": precSeq,
				"groupSeq":      grp["groupSeq"],
				"itemSeq":       item["itemSeq"],
				"itemTitle":     item["title"],
				"checkedYn":     "Y",
				"answer":        "",
				"groupTitle":    grp["groupTitle"],
				"question":      nil,
				"type":          grp["type"],
			})
		}
	}
	if len(answers) == 0 {
		return "[]"
	}
	b, err := json.Marshal(answers)
	if err != nil {
		return "[]"
	}
	return string(b)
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
	switch val := v.(type) {
	case string:
		return val
	case float64:
		if val == float64(int64(val)) {
			return fmt.Sprintf("%d", int64(val))
		}
		return fmt.Sprintf("%v", val)
	default:
		return fmt.Sprintf("%v", val)
	}
}
