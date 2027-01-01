package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"aosphere/internal/auth"
	"aosphere/internal/finance"
)

func (a *API) registerFinancePhase4BRoutes(mux *http.ServeMux) {
	if a.store == nil || a.store.DB() == nil {
		return
	}
	paymentsSvc := finance.NewPaymentGatewayService(a.store.DB())
	taxEngine := finance.NewTaxEngine(a.store.DB())
	reconSvc := finance.NewReconciliationService(a.store.DB())
	fiscalSvc := finance.NewFiscalPeriodService(a.store.DB())

	// ----------------- 1. PAYMENT GATEWAYS & WEBHOOKS (STRIPE & LEMON SQUEEZY) -----------------
	mux.HandleFunc("/api/payments/config", func(w http.ResponseWriter, r *http.Request) {
		authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
		if !ok {
			return
		}
		if r.Method == http.MethodGet {
			configs, err := paymentsSvc.ListConfigs(r.Context(), authCtx.OrgID)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, configs)
			return
		}
		if r.Method == http.MethodPost {
			var cfg finance.GatewayConfig
			if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
				http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
				return
			}
			cfg.OrgID = authCtx.OrgID
			saved, err := paymentsSvc.SaveConfig(r.Context(), cfg)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = a.store.LogAuditForOrg(authCtx.OrgID, "human", authCtx.UserID, "PAYMENT_GATEWAY_CONFIG", "payment_gateway_configs", saved.ID,
				fmt.Sprintf("Updated %s gateway configuration (live=%v, enabled=%v)", saved.Provider, saved.IsLive, saved.IsEnabled), "{}")
			writeJSON(w, saved)
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	})

	mux.HandleFunc("/api/payments/checkout", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
		if !ok {
			return
		}
		var req struct {
			InvoiceID string `json:"invoice_id"`
			Provider  string `json:"provider"`
			Currency  string `json:"currency"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.InvoiceID == "" {
			http.Error(w, "invoice_id is required", http.StatusBadRequest)
			return
		}
		sess, err := paymentsSvc.CreateCheckoutSession(r.Context(), authCtx.OrgID, req.InvoiceID, req.Provider, req.Currency)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, sess)
	})

	mux.HandleFunc("/api/payments/sessions", func(w http.ResponseWriter, r *http.Request) {
		authCtx, ok := a.requireAuth(w, r, auth.PermRead)
		if !ok {
			return
		}
		sessions, err := paymentsSvc.ListSessions(r.Context(), authCtx.OrgID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, sessions)
	})

	// Public Stripe Webhook Endpoint with HMAC-SHA256 signature verification & idempotency
	mux.HandleFunc("/api/webhooks/stripe", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			http.Error(w, "failed reading body", http.StatusBadRequest)
			return
		}

		// Parse minimal event envelope first to extract org_id if available
		var evt struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Data struct {
				Object struct {
					ID       string            `json:"id"`
					Metadata map[string]string `json:"metadata"`
				} `json:"object"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &evt); err != nil {
			http.Error(w, "invalid JSON payload", http.StatusBadRequest)
			return
		}
		orgID := evt.Data.Object.Metadata["org_id"]
		if orgID == "" {
			orgID = "org_default"
		}

		cfg, err := paymentsSvc.GetConfigRaw(r.Context(), orgID, "stripe")
		if err != nil || cfg.WebhookSecret == "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]string{"error": "stripe webhook secret not configured"})
			return
		}

		sigHeader := r.Header.Get("Stripe-Signature")
		if err := finance.VerifyStripeSignature(body, sigHeader, cfg.WebhookSecret, 5*time.Minute); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			writeJSON(w, map[string]string{"error": "signature_verification_failed", "message": err.Error()})
			return
		}

		if evt.ID == "" {
			evt.ID = "evt_stripe_" + evt.Data.Object.ID
		}
		if err := paymentsSvc.MarkWebhookEventProcessed(r.Context(), orgID, "stripe", evt.ID, evt.Type, body); err != nil {
			if errors.Is(err, finance.ErrDuplicateWebhookEvent) {
				writeJSON(w, map[string]interface{}{"status": "duplicate_ignored", "event_id": evt.ID})
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		invoiceID := evt.Data.Object.Metadata["invoice_id"]
		if evt.Type == "checkout.session.completed" {
			if sessOrg, sessInv, err := paymentsSvc.CompleteSessionBySessionID(r.Context(), evt.Data.Object.ID); err == nil {
				if orgID == "org_default" && sessOrg != "" {
					orgID = sessOrg
				}
				if invoiceID == "" {
					invoiceID = sessInv
				}
			}
			if invoiceID != "" {
				sysAuth := &auth.AuthContext{
					UserID: "stripe_webhook",
					OrgID:  orgID,
					Name:   "Stripe Webhook",
					Role:   auth.RoleAdmin,
				}
				inv, err := a.service.PayInvoice(r.Context(), orgID, invoiceID, sysAuth, "stripe_evt_"+evt.ID)
				if err != nil {
					writeJSON(w, map[string]interface{}{"status": "received_with_warning", "event_id": evt.ID, "warning": err.Error()})
					return
				}
				a.BroadcastForOrg(orgID, "invoice_paid", fmt.Sprintf("{\"invoice_number\":\"%s\",\"provider\":\"stripe\"}", inv.InvoiceNumber))
				writeJSON(w, map[string]interface{}{"status": "settled", "event_id": evt.ID, "invoice_id": inv.ID, "invoice_number": inv.InvoiceNumber})
				return
			}
		}

		writeJSON(w, map[string]interface{}{"status": "processed", "event_id": evt.ID, "type": evt.Type})
	})

	// Public Lemon Squeezy Webhook Endpoint
	mux.HandleFunc("/api/webhooks/lemonsqueezy", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			http.Error(w, "failed reading body", http.StatusBadRequest)
			return
		}

		var evt struct {
			Meta struct {
				EventName  string            `json:"event_name"`
				CustomData map[string]string `json:"custom_data"`
			} `json:"meta"`
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &evt); err != nil {
			http.Error(w, "invalid JSON payload", http.StatusBadRequest)
			return
		}
		orgID := evt.Meta.CustomData["org_id"]
		if orgID == "" {
			orgID = "org_default"
		}

		cfg, err := paymentsSvc.GetConfigRaw(r.Context(), orgID, "lemonsqueezy")
		if err != nil || cfg.WebhookSecret == "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]string{"error": "lemonsqueezy webhook secret not configured"})
			return
		}

		sigHeader := r.Header.Get("X-Signature")
		if err := finance.VerifyLemonSqueezySignature(body, sigHeader, cfg.WebhookSecret); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			writeJSON(w, map[string]string{"error": "signature_verification_failed", "message": err.Error()})
			return
		}

		eventID := "ls_" + evt.Meta.EventName + "_" + evt.Data.ID
		if err := paymentsSvc.MarkWebhookEventProcessed(r.Context(), orgID, "lemonsqueezy", eventID, evt.Meta.EventName, body); err != nil {
			if errors.Is(err, finance.ErrDuplicateWebhookEvent) {
				writeJSON(w, map[string]interface{}{"status": "duplicate_ignored", "event_id": eventID})
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		invoiceID := evt.Meta.CustomData["invoice_id"]
		if evt.Meta.EventName == "order_created" && invoiceID != "" {
			sysAuth := &auth.AuthContext{
				UserID: "lemonsqueezy_webhook",
				OrgID:  orgID,
				Name:   "Lemon Squeezy Webhook",
				Role:   auth.RoleAdmin,
			}
			inv, err := a.service.PayInvoice(r.Context(), orgID, invoiceID, sysAuth, "ls_evt_"+eventID)
			if err != nil {
				writeJSON(w, map[string]interface{}{"status": "received_with_warning", "event_id": eventID, "warning": err.Error()})
				return
			}
			a.BroadcastForOrg(orgID, "invoice_paid", fmt.Sprintf("{\"invoice_number\":\"%s\",\"provider\":\"lemonsqueezy\"}", inv.InvoiceNumber))
			writeJSON(w, map[string]interface{}{"status": "settled", "event_id": eventID, "invoice_id": inv.ID, "invoice_number": inv.InvoiceNumber})
			return
		}

		writeJSON(w, map[string]interface{}{"status": "processed", "event_id": eventID, "type": evt.Meta.EventName})
	})

	// ----------------- 2. MULTI-JURISDICTION TAX ENGINE -----------------
	mux.HandleFunc("/api/tax/rules", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
			if !ok {
				return
			}
			var rule finance.TaxRule
			if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
				http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
				return
			}
			rule.OrgID = authCtx.OrgID
			created, err := taxEngine.CreateRule(r.Context(), rule)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, created)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermRead)
		if !ok {
			return
		}
		rules, err := taxEngine.ListRules(r.Context(), authCtx.OrgID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, rules)
	})

	mux.HandleFunc("/api/tax/calculate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermRead)
		if !ok {
			return
		}
		var req finance.TaxCalculationRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		res, err := taxEngine.Calculate(r.Context(), authCtx.OrgID, req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, res)
	})

	// ----------------- 3. BANK RECONCILIATION & STATEMENT IMPORT -----------------
	mux.HandleFunc("/api/reconciliation/statements", func(w http.ResponseWriter, r *http.Request) {
		authCtx, ok := a.requireAuth(w, r, auth.PermRead)
		if !ok {
			return
		}
		stmts, err := reconSvc.ListStatements(r.Context(), authCtx.OrgID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, stmts)
	})

	mux.HandleFunc("/api/reconciliation/import", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
		if !ok {
			return
		}
		var req struct {
			AccountCode string `json:"account_code"`
			Filename    string `json:"filename"`
			Format      string `json:"format"`
			Content     string `json:"content"`
			AutoMatch   bool   `json:"auto_match"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.Content) == "" {
			http.Error(w, "statement content is required", http.StatusBadRequest)
			return
		}
		if req.Filename == "" {
			req.Filename = "statement." + strings.ToLower(req.Format)
		}
		stmt, txs, err := reconSvc.ImportStatement(r.Context(), authCtx.OrgID, req.AccountCode, req.Filename, req.Format, req.Content, authCtx.Name)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		matched := 0
		if req.AutoMatch {
			matched, _ = reconSvc.AutoMatch(r.Context(), authCtx.OrgID, stmt.ID)
			stmt.MatchedCount = matched
			stmt.UnmatchedCount = stmt.TransactionCount - matched
		}
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]interface{}{
			"statement":     stmt,
			"transactions":  txs,
			"auto_matched":  matched,
		})
	})

	mux.HandleFunc("/api/reconciliation/transactions", func(w http.ResponseWriter, r *http.Request) {
		authCtx, ok := a.requireAuth(w, r, auth.PermRead)
		if !ok {
			return
		}
		stmtID := r.URL.Query().Get("statement_id")
		status := r.URL.Query().Get("status")
		txs, err := reconSvc.ListTransactions(r.Context(), authCtx.OrgID, stmtID, status)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, txs)
	})

	mux.HandleFunc("/api/reconciliation/auto-match", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
		if !ok {
			return
		}
		var req struct {
			StatementID string `json:"statement_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		count, err := reconSvc.AutoMatch(r.Context(), authCtx.OrgID, req.StatementID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]interface{}{"matched_count": count})
	})

	mux.HandleFunc("/api/reconciliation/match", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
		if !ok {
			return
		}
		var req struct {
			TransactionID string `json:"transaction_id"`
			MatchType     string `json:"match_type"`
			MatchID       string `json:"match_id"`
			Status        string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := reconSvc.ManualMatch(r.Context(), authCtx.OrgID, req.TransactionID, req.MatchType, req.MatchID, req.Status); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("/api/reconciliation/rules", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
			if !ok {
				return
			}
			var rule finance.ReconciliationRule
			if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
				http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
				return
			}
			rule.OrgID = authCtx.OrgID
			created, err := reconSvc.CreateRule(r.Context(), rule)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, created)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermRead)
		if !ok {
			return
		}
		rules, err := reconSvc.ListRules(r.Context(), authCtx.OrgID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, rules)
	})

	// ----------------- 4. FISCAL PERIODS & YEAR-END CLOSE -----------------
	mux.HandleFunc("/api/fiscal/periods", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
			if !ok {
				return
			}
			var p finance.FiscalPeriod
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
				return
			}
			p.OrgID = authCtx.OrgID
			created, err := fiscalSvc.CreatePeriod(r.Context(), p)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, created)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermRead)
		if !ok {
			return
		}
		periods, err := fiscalSvc.ListPeriods(r.Context(), authCtx.OrgID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, periods)
	})

	mux.HandleFunc("/api/fiscal/periods/lock", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
		if !ok {
			return
		}
		var req struct {
			PeriodID string `json:"period_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PeriodID == "" {
			http.Error(w, "period_id is required", http.StatusBadRequest)
			return
		}
		p, err := fiscalSvc.LockPeriod(r.Context(), authCtx.OrgID, req.PeriodID, authCtx.Name)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, p)
	})

	mux.HandleFunc("/api/fiscal/periods/reopen", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermAdmin)
		if !ok {
			return
		}
		var req struct {
			PeriodID string `json:"period_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PeriodID == "" {
			http.Error(w, "period_id is required", http.StatusBadRequest)
			return
		}
		p, err := fiscalSvc.ReopenPeriod(r.Context(), authCtx.OrgID, req.PeriodID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, p)
	})

	mux.HandleFunc("/api/fiscal/year-end-close", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		authCtx, ok := a.requireAuth(w, r, auth.PermManageFinance)
		if !ok {
			return
		}
		var req struct {
			PeriodID string `json:"period_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PeriodID == "" {
			http.Error(w, "period_id is required", http.StatusBadRequest)
			return
		}
		res, err := fiscalSvc.YearEndClose(r.Context(), authCtx.OrgID, req.PeriodID, authCtx.Name)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = a.store.LogAuditForOrg(authCtx.OrgID, "human", authCtx.UserID, "YEAR_END_CLOSE", "fiscal_periods", req.PeriodID,
			fmt.Sprintf("Year-End Close completed for %s (Net Income: %s)", res.Period.Name, finance.FormatUSD(res.NetIncomeCents)), "{}")
		writeJSON(w, res)
	})
}
