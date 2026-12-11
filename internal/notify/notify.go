package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/worker"
)

// Notifier dispatches reservation outcome and pre-check alert notifications.
type Notifier interface {
	SendHeld(ctx context.Context, spec worker.JobSpec, outcome worker.JobOutcome) error
	SendAlert(ctx context.Context, title, message string) error
}

// WebhookNotifier sends Discord or Telegram notifications using standard net/http.
type WebhookNotifier struct {
	provider         string
	webhookURL       string
	telegramBotToken string
	telegramChatID   string
	client           *http.Client
}

// NewWebhookNotifier creates a configured Discord/Telegram/noop notifier.
func NewWebhookNotifier(cfg config.Config) *WebhookNotifier {
	timeout := time.Duration(cfg.Notify.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &WebhookNotifier{
		provider:         strings.ToLower(strings.TrimSpace(cfg.Notify.Provider)),
		webhookURL:       strings.TrimSpace(cfg.WebhookURL),
		telegramBotToken: strings.TrimSpace(cfg.TelegramBotToken),
		telegramChatID:   strings.TrimSpace(cfg.TelegramChatID),
		client:           &http.Client{Timeout: timeout},
	}
}

// SendHeld dispatches an immediate payment-link notification when a slot is HELD.
func (n *WebhookNotifier) SendHeld(ctx context.Context, spec worker.JobSpec, outcome worker.JobOutcome) error {
	if n.provider == "" || n.provider == "none" {
		return nil
	}

	payURL := outcome.Result.PaymentURL
	if payURL == "" {
		payURL = "https://app.catchtable.co.kr/ct/mydining/my/planned"
	}

	msg := fmt.Sprintf(
		"[CATCHTABLE HELD] %s (%s)\nDate: %s | Time: %s | Party: %d\nHold ID: %s\nContinue / Payment URL: %s\nExpires At: %s\nElapsed: %.2fms | RTT: %.2fms | Offset: %.2fms",
		spec.ShopName, spec.ShopID,
		spec.TargetDate, outcome.Result.HeldTime, spec.PartySize,
		outcome.Result.HoldID,
		payURL,
		outcome.Result.ExpiresAt,
		outcome.Result.TotalElapsedMS,
		outcome.Result.MedianRTTMS,
		outcome.Result.ClockOffsetMS,
	)

	return n.dispatchText(ctx, msg)
}

// SendAlert sends an operational alert (e.g. session expiry detected 30m before open).
func (n *WebhookNotifier) SendAlert(ctx context.Context, title, message string) error {
	if n.provider == "" || n.provider == "none" {
		return nil
	}
	return n.dispatchText(ctx, fmt.Sprintf("[%s] %s", title, message))
}

func (n *WebhookNotifier) dispatchText(ctx context.Context, msg string) error {
	switch n.provider {
	case "discord":
		if n.webhookURL == "" {
			return nil
		}
		return n.postJSON(ctx, n.webhookURL, map[string]string{"content": msg})
	case "telegram":
		if n.telegramBotToken == "" || n.telegramChatID == "" {
			return nil
		}
		endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", n.telegramBotToken)
		return n.postJSON(ctx, endpoint, map[string]string{
			"chat_id": n.telegramChatID,
			"text":    msg,
		})
	default:
		return fmt.Errorf("unsupported notify provider %q", n.provider)
	}
}

func (n *WebhookNotifier) postJSON(ctx context.Context, targetURL string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build webhook request: %s", config.SanitizeText(err.Error(), n.webhookURL, n.telegramBotToken))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("send webhook: %s", config.SanitizeText(err.Error(), n.webhookURL, n.telegramBotToken))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}
