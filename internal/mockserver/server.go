package mockserver

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// AttemptRecord captures an incoming hold request seen by the mock server.
type AttemptRecord struct {
	Time          string    `json:"time"`
	ReceivedAt    time.Time `json:"received_at"`
	ArrivalDeltaMS float64  `json:"arrival_delta_ms"`
	Code          string    `json:"code"`
	HTTPStatus    int       `json:"http_status"`
}

// Options configures mock server behavior for testing and local verification.
type Options struct {
	OpenAt          time.Time
	SoldOutTimes    map[string]bool
	RequireCookie   string
	SimulateStatus  int
	ArtificialDelay time.Duration
}

// Server simulates CatchTable endpoints with millisecond-accurate open timing.
type Server struct {
	mu           sync.Mutex
	openAt       time.Time
	soldOutTimes map[string]bool
	heldTimes    map[string]bool
	requireCookie string
	simStatus    int
	delay        time.Duration
	attempts     []AttemptRecord
	newConns     atomic.Int64
	totalReqs    atomic.Int64
}

// New creates a new mock server handler.
func New(opts Options) *Server {
	soldOut := make(map[string]bool, len(opts.SoldOutTimes))
	for k, v := range opts.SoldOutTimes {
		soldOut[k] = v
	}
	return &Server{
		openAt:        opts.OpenAt,
		soldOutTimes:  soldOut,
		heldTimes:     make(map[string]bool),
		requireCookie: opts.RequireCookie,
		simStatus:     opts.SimulateStatus,
		delay:         opts.ArtificialDelay,
	}
}

// SetOpenAt updates the reservation open timestamp dynamically.
func (s *Server) SetOpenAt(t time.Time) {
	s.mu.Lock()
	s.openAt = t
	s.heldTimes = make(map[string]bool)
	s.attempts = nil
	s.mu.Unlock()
}

// ConnState tracks new TCP connections to verify Keep-Alive reuse.
func (s *Server) ConnState(_ net.Conn, state http.ConnState) {
	if state == http.StateNew {
		s.newConns.Add(1)
	}
}

// NewConnCount returns how many TCP connections were established.
func (s *Server) NewConnCount() int64 {
	return s.newConns.Load()
}

// TotalReqCount returns total HTTP requests served.
func (s *Server) TotalReqCount() int64 {
	return s.totalReqs.Load()
}

// Attempts returns a copy of all recorded hold attempts.
func (s *Server) Attempts() []AttemptRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AttemptRecord, len(s.attempts))
	copy(out, s.attempts)
	return out
}

// Handler returns the HTTP mux for the mock server.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", s.handleHealth)
	mux.HandleFunc("/api/v1/session", s.handleSession)
	mux.HandleFunc("/api/v1/shops", s.handleShops)
	mux.HandleFunc("/api/v1/reservations/hold", s.handleHold)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.totalReqs.Add(1)
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	now := time.Now().UTC()
	w.Header().Set("Date", now.Format(http.TimeFormat))
	w.Header().Set("X-Server-Time-Ms", fmt.Sprintf("%d", now.UnixMilli()))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":         "ok",
		"server_time_ms": now.UnixMilli(),
	})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	s.totalReqs.Add(1)
	w.Header().Set("Content-Type", "application/json")
	if s.requireCookie != "" && r.Header.Get("Cookie") != s.requireCookie {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authenticated": false,
			"code":          "UNAUTHORIZED",
		})
		return
	}
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"authenticated": true,
		"user_label":    "mock_sniper_user",
	})
}

func (s *Server) handleShops(w http.ResponseWriter, r *http.Request) {
	s.totalReqs.Add(1)
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	catalog := []map[string]string{
		{"shop_id": "shop-mingles-01", "shop_name": "Mingles", "open_policy": "1st of month 00:00 KST"},
		{"shop_id": "shop-mosu-02", "shop_name": "Mosu Seoul", "open_policy": "Daily 15:00 KST"},
		{"shop_id": "shop-born-03", "shop_name": "Born & Bred", "open_policy": "Monday 10:00 KST"},
	}
	var filtered []map[string]string
	for _, item := range catalog {
		if q == "" || strings.Contains(strings.ToLower(item["shop_name"]), q) || strings.Contains(strings.ToLower(item["shop_id"]), q) {
			filtered = append(filtered, item)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"shops": filtered,
	})
}

func (s *Server) handleHold(w http.ResponseWriter, r *http.Request) {
	s.totalReqs.Add(1)
	now := time.Now()
	if s.delay > 0 {
		time.Sleep(s.delay)
	}

	var req struct {
		ShopID    string `json:"shop_id"`
		Date      string `json:"date"`
		Time      string `json:"time"`
		PartySize int    `json:"party_size"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "BAD_REQUEST"})
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.simStatus == http.StatusTooManyRequests || s.simStatus == http.StatusForbidden {
		s.attempts = append(s.attempts, AttemptRecord{
			Time:       req.Time,
			ReceivedAt: now,
			Code:       fmt.Sprintf("HTTP_%d", s.simStatus),
			HTTPStatus: s.simStatus,
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s.simStatus)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": fmt.Sprintf("HTTP_%d", s.simStatus)})
		return
	}

	deltaMS := float64(now.Sub(s.openAt).Microseconds()) / 1000.0
	w.Header().Set("Content-Type", "application/json")

	if now.Before(s.openAt) {
		s.attempts = append(s.attempts, AttemptRecord{
			Time:           req.Time,
			ReceivedAt:     now,
			ArrivalDeltaMS: deltaMS,
			Code:           "NOT_OPEN_YET",
			HTTPStatus:     http.StatusOK,
		})
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":             "NOT_OPEN_YET",
			"arrival_delta_ms": deltaMS,
			"server_time_ms":   now.UnixMilli(),
		})
		return
	}

	if s.soldOutTimes[req.Time] || s.heldTimes[req.Time] {
		s.attempts = append(s.attempts, AttemptRecord{
			Time:           req.Time,
			ReceivedAt:     now,
			ArrivalDeltaMS: deltaMS,
			Code:           "SOLD_OUT",
			HTTPStatus:     http.StatusOK,
		})
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":             "SOLD_OUT",
			"arrival_delta_ms": deltaMS,
		})
		return
	}

	s.heldTimes[req.Time] = true
	holdID := fmt.Sprintf("hold-%s-%d", req.ShopID, now.UnixMilli())
	s.attempts = append(s.attempts, AttemptRecord{
		Time:           req.Time,
		ReceivedAt:     now,
		ArrivalDeltaMS: deltaMS,
		Code:           "HELD",
		HTTPStatus:     http.StatusOK,
	})
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":             "HELD",
		"hold_id":          holdID,
		"payment_url":      "https://mock.catchtable.local/pay/" + holdID,
		"expires_at":       now.Add(10 * time.Minute).UTC().Format(time.RFC3339),
		"arrival_delta_ms": deltaMS,
	})
}
