package finance

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrInvalidWebhookSignature = errors.New("invalid webhook signature")
	ErrWebhookTimestampExpired = errors.New("webhook signature timestamp outside tolerance")
	ErrDuplicateWebhookEvent   = errors.New("webhook event already processed")
	ErrGatewayNotConfigured    = errors.New("payment gateway not configured or disabled")
)

// GatewayConfig represents Stripe or Lemon Squeezy credentials for an organization
type GatewayConfig struct {
	ID             string    `json:"id"`
	OrgID          string    `json:"org_id"`
	Provider       string    `json:"provider"` // "stripe" | "lemonsqueezy"
	APIKey         string    `json:"api_key"`
	PublishableKey string    `json:"publishable_key"`
	WebhookSecret  string    `json:"webhook_secret"`
	IsLive         bool      `json:"is_live"`
	IsEnabled      bool      `json:"is_enabled"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Redacted returns a copy safe for API responses
func (c GatewayConfig) Redacted() GatewayConfig {
	if c.APIKey != "" {
		c.APIKey = "********"
	}
	if c.WebhookSecret != "" {
		c.WebhookSecret = "********"
	}
	return c
}

// PaymentSession represents a checkout/payment link generated for an invoice
type PaymentSession struct {
	ID           string     `json:"id"`
	OrgID        string     `json:"org_id"`
	InvoiceID    string     `json:"invoice_id"`
	Provider     string     `json:"provider"`
	SessionID    string     `json:"session_id"`
	PaymentURL   string     `json:"payment_url"`
	AmountCents  int64      `json:"amount_cents"`
	Currency     string     `json:"currency"`
	Status       string     `json:"status"`
	MetadataJSON string     `json:"metadata_json"`
	CreatedAt    time.Time  `json:"created_at"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
}

// VerifyStripeSignature verifies a Stripe-Signature header (`t=<ts>,v1=<hex>`) using HMAC-SHA256.
// Zero external dependencies.
func VerifyStripeSignature(payload []byte, sigHeader, secret string, tolerance time.Duration) error {
	if sigHeader == "" || secret == "" {
		return ErrInvalidWebhookSignature
	}

	var timestamp string
	var signatures []string
	for _, part := range strings.Split(sigHeader, ",") {
		part = strings.TrimSpace(part)
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "t":
			timestamp = kv[1]
		case "v1":
			signatures = append(signatures, kv[1])
		}
	}

	if timestamp == "" || len(signatures) == 0 {
		return fmt.Errorf("%w: missing timestamp or v1 signature", ErrInvalidWebhookSignature)
	}

	tsInt, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: invalid timestamp", ErrInvalidWebhookSignature)
	}
	if tolerance > 0 {
		diff := time.Since(time.Unix(tsInt, 0))
		if diff < 0 {
			diff = -diff
		}
		if diff > tolerance {
			return ErrWebhookTimestampExpired
		}
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(payload)
	expected := mac.Sum(nil)

	for _, sigHex := range signatures {
		sigBytes, err := hex.DecodeString(sigHex)
		if err != nil {
			continue
		}
		if hmac.Equal(expected, sigBytes) {
			return nil
		}
	}

	return ErrInvalidWebhookSignature
}

// ComputeStripeSignature builds a valid Stripe-Signature header (useful for tests and local webhook replay)
func ComputeStripeSignature(payload []byte, secret string, ts time.Time) string {
	timestamp := strconv.FormatInt(ts.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(payload)
	return fmt.Sprintf("t=%s,v1=%s", timestamp, hex.EncodeToString(mac.Sum(nil)))
}

// VerifyLemonSqueezySignature verifies Lemon Squeezy X-Signature header (HMAC-SHA256 hex digest).
func VerifyLemonSqueezySignature(payload []byte, sigHex, secret string) error {
	if sigHex == "" || secret == "" {
		return ErrInvalidWebhookSignature
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil {
		return fmt.Errorf("%w: invalid hex signature", ErrInvalidWebhookSignature)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	expected := mac.Sum(nil)
	if !hmac.Equal(expected, sigBytes) {
		return ErrInvalidWebhookSignature
	}
	return nil
}

// ComputeLemonSqueezySignature builds a valid X-Signature hex digest
func ComputeLemonSqueezySignature(payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// PaymentGatewayService manages configs, checkout sessions, and idempotent webhook persistence
type PaymentGatewayService struct {
	db *sql.DB
}

func NewPaymentGatewayService(db *sql.DB) *PaymentGatewayService {
	return &PaymentGatewayService{db: db}
}

func (p *PaymentGatewayService) SaveConfig(ctx context.Context, cfg GatewayConfig) (*GatewayConfig, error) {
	if cfg.OrgID == "" {
		cfg.OrgID = "org_default"
	}
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider != "stripe" && provider != "lemonsqueezy" {
		return nil, fmt.Errorf("unsupported provider %q: must be 'stripe' or 'lemonsqueezy'", cfg.Provider)
	}
	cfg.Provider = provider

	// Preserve existing secret values if redacted placeholder was sent back by UI
	existing, _ := p.GetConfigRaw(ctx, cfg.OrgID, provider)
	if existing != nil {
		if cfg.APIKey == "********" || cfg.APIKey == "" {
			cfg.APIKey = existing.APIKey
		}
		if cfg.WebhookSecret == "********" || cfg.WebhookSecret == "" {
			cfg.WebhookSecret = existing.WebhookSecret
		}
	}

	if cfg.ID == "" {
		if existing != nil {
			cfg.ID = existing.ID
		} else {
			cfg.ID = "pgc_" + uuid.New().String()[:8]
		}
	}
	cfg.UpdatedAt = time.Now().UTC()

	_, err := p.db.ExecContext(ctx, `
		INSERT INTO payment_gateway_configs (id, org_id, provider, api_key, publishable_key, webhook_secret, is_live, is_enabled, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(org_id, provider) DO UPDATE SET
			api_key = excluded.api_key,
			publishable_key = excluded.publishable_key,
			webhook_secret = excluded.webhook_secret,
			is_live = excluded.is_live,
			is_enabled = excluded.is_enabled,
			updated_at = excluded.updated_at`,
		cfg.ID, cfg.OrgID, cfg.Provider, cfg.APIKey, cfg.PublishableKey, cfg.WebhookSecret, cfg.IsLive, cfg.IsEnabled, cfg.UpdatedAt)
	if err != nil {
		return nil, err
	}

	redacted := cfg.Redacted()
	return &redacted, nil
}

func (p *PaymentGatewayService) GetConfigRaw(ctx context.Context, orgID, provider string) (*GatewayConfig, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	var cfg GatewayConfig
	err := p.db.QueryRowContext(ctx, `
		SELECT id, org_id, provider, api_key, publishable_key, webhook_secret, is_live, is_enabled, updated_at
		FROM payment_gateway_configs WHERE org_id = ? AND provider = ?`,
		orgID, strings.ToLower(provider)).Scan(
		&cfg.ID, &cfg.OrgID, &cfg.Provider, &cfg.APIKey, &cfg.PublishableKey, &cfg.WebhookSecret,
		&cfg.IsLive, &cfg.IsEnabled, &cfg.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (p *PaymentGatewayService) ListConfigs(ctx context.Context, orgID string) ([]GatewayConfig, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	rows, err := p.db.QueryContext(ctx, `
		SELECT id, org_id, provider, api_key, publishable_key, webhook_secret, is_live, is_enabled, updated_at
		FROM payment_gateway_configs WHERE org_id = ? ORDER BY provider ASC`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make([]GatewayConfig, 0)
	for rows.Next() {
		var cfg GatewayConfig
		if err := rows.Scan(&cfg.ID, &cfg.OrgID, &cfg.Provider, &cfg.APIKey, &cfg.PublishableKey, &cfg.WebhookSecret,
			&cfg.IsLive, &cfg.IsEnabled, &cfg.UpdatedAt); err != nil {
			return nil, err
		}
		res = append(res, cfg.Redacted())
	}
	return res, nil
}

func (p *PaymentGatewayService) CreateCheckoutSession(ctx context.Context, orgID, invoiceID, provider, currency string) (*PaymentSession, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		provider = "stripe"
	}
	if provider != "stripe" && provider != "lemonsqueezy" {
		return nil, fmt.Errorf("unsupported provider %q", provider)
	}
	if currency == "" {
		currency = "USD"
	}

	var invNumber string
	var totalAmount float64
	var status string
	err := p.db.QueryRowContext(ctx, `SELECT invoice_number, total_amount, status FROM invoices WHERE id = ? AND org_id = ?`,
		invoiceID, orgID).Scan(&invNumber, &totalAmount, &status)
	if err != nil {
		return nil, fmt.Errorf("invoice %s not found: %w", invoiceID, err)
	}
	if status == "paid" {
		return nil, fmt.Errorf("invoice %s is already paid", invNumber)
	}

	amountCents := DollarsToCents(totalAmount)
	id := "ps_" + uuid.New().String()[:8]
	var sessionID, paymentURL string
	if provider == "stripe" {
		sessionID = "cs_test_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:24]
		paymentURL = fmt.Sprintf("https://checkout.stripe.com/c/pay/%s", sessionID)
	} else {
		sessionID = "ls_chk_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:20]
		paymentURL = fmt.Sprintf("https://store.lemonsqueezy.com/checkout/buy/%s", sessionID)
	}

	metaBytes, _ := json.Marshal(map[string]interface{}{
		"invoice_id":     invoiceID,
		"invoice_number": invNumber,
		"org_id":         orgID,
	})
	now := time.Now().UTC()

	_, err = p.db.ExecContext(ctx, `
		INSERT INTO payment_sessions (id, org_id, invoice_id, provider, session_id, payment_url, amount_cents, currency, status, metadata_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		id, orgID, invoiceID, provider, sessionID, paymentURL, amountCents, strings.ToUpper(currency), string(metaBytes), now)
	if err != nil {
		return nil, err
	}

	return &PaymentSession{
		ID:           id,
		OrgID:        orgID,
		InvoiceID:    invoiceID,
		Provider:     provider,
		SessionID:    sessionID,
		PaymentURL:   paymentURL,
		AmountCents:  amountCents,
		Currency:     strings.ToUpper(currency),
		Status:       "pending",
		MetadataJSON: string(metaBytes),
		CreatedAt:    now,
	}, nil
}

func (p *PaymentGatewayService) ListSessions(ctx context.Context, orgID string) ([]PaymentSession, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	rows, err := p.db.QueryContext(ctx, `
		SELECT id, org_id, invoice_id, provider, session_id, payment_url, amount_cents, currency, status, metadata_json, created_at, completed_at
		FROM payment_sessions WHERE org_id = ? ORDER BY created_at DESC LIMIT 100`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	sessions := make([]PaymentSession, 0)
	for rows.Next() {
		var s PaymentSession
		var completed sql.NullTime
		if err := rows.Scan(&s.ID, &s.OrgID, &s.InvoiceID, &s.Provider, &s.SessionID, &s.PaymentURL,
			&s.AmountCents, &s.Currency, &s.Status, &s.MetadataJSON, &s.CreatedAt, &completed); err != nil {
			return nil, err
		}
		if completed.Valid {
			t := completed.Time
			s.CompletedAt = &t
		}
		sessions = append(sessions, s)
	}
	return sessions, nil
}

// MarkWebhookEventProcessed records an event ID to ensure idempotent webhook handling.
// Returns ErrDuplicateWebhookEvent if already processed.
func (p *PaymentGatewayService) MarkWebhookEventProcessed(ctx context.Context, orgID, provider, eventID, eventType string, payload []byte) error {
	if orgID == "" {
		orgID = "org_default"
	}
	var exists int
	_ = p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM webhook_events_processed WHERE provider = ? AND event_id = ?`, provider, eventID).Scan(&exists)
	if exists > 0 {
		return ErrDuplicateWebhookEvent
	}
	id := "whp_" + uuid.New().String()[:8]
	_, err := p.db.ExecContext(ctx, `
		INSERT INTO webhook_events_processed (id, org_id, provider, event_id, event_type, payload_json, processed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, orgID, provider, eventID, eventType, string(payload), time.Now().UTC())
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return ErrDuplicateWebhookEvent
		}
		return err
	}
	return nil
}

// CompleteSessionBySessionID marks a checkout session completed and returns (orgID, invoiceID)
func (p *PaymentGatewayService) CompleteSessionBySessionID(ctx context.Context, sessionID string) (string, string, error) {
	var orgID, invoiceID string
	err := p.db.QueryRowContext(ctx, `SELECT org_id, invoice_id FROM payment_sessions WHERE session_id = ?`, sessionID).
		Scan(&orgID, &invoiceID)
	if err != nil {
		return "", "", err
	}
	now := time.Now().UTC()
	_, err = p.db.ExecContext(ctx, `UPDATE payment_sessions SET status = 'completed', completed_at = ? WHERE session_id = ?`, now, sessionID)
	if err != nil {
		return "", "", err
	}
	return orgID, invoiceID, nil
}
