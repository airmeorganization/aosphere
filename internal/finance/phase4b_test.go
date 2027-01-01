package finance_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"aosphere/internal/db"
	"aosphere/internal/finance"
	"aosphere/internal/ledger"
)

func initPhase4BTestDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), name)
	sqlDB, err := db.InitDB(dbPath, false)
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	if _, err := sqlDB.Exec(`INSERT OR IGNORE INTO organizations (id, name, slug) VALUES ('org_default', 'Test Org', 'test-org')`); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if err := db.EnsureOrgFinanceDefaults(sqlDB, "org_default"); err != nil {
		t.Fatalf("seed finance defaults: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	return sqlDB
}

func TestPhase4B_StripeAndLemonSqueezySignatures(t *testing.T) {
	payload := []byte(`{"id":"evt_1","type":"checkout.session.completed"}`)
	secret := "whsec_test_secret_123"
	now := time.Now()

	sig := finance.ComputeStripeSignature(payload, secret, now)
	if err := finance.VerifyStripeSignature(payload, sig, secret, 5*time.Minute); err != nil {
		t.Fatalf("expected valid stripe signature, got error: %v", err)
	}
	if err := finance.VerifyStripeSignature(payload, sig, "wrong_secret", 5*time.Minute); err == nil {
		t.Fatal("expected error with wrong stripe secret")
	}
	oldSig := finance.ComputeStripeSignature(payload, secret, now.Add(-15*time.Minute))
	if err := finance.VerifyStripeSignature(payload, oldSig, secret, 5*time.Minute); err == nil {
		t.Fatal("expected timestamp tolerance error")
	}

	lsSig := finance.ComputeLemonSqueezySignature(payload, secret)
	if err := finance.VerifyLemonSqueezySignature(payload, lsSig, secret); err != nil {
		t.Fatalf("expected valid lemon squeezy signature, got error: %v", err)
	}
	if err := finance.VerifyLemonSqueezySignature(payload, "deadbeef", secret); err == nil {
		t.Fatal("expected error with invalid lemon squeezy signature")
	}
}

func TestPhase4B_PaymentGatewayCheckoutAndIdempotency(t *testing.T) {
	sqlDB := initPhase4BTestDB(t, "pg_test.db")

	ctx := context.Background()
	svc := finance.NewPaymentGatewayService(sqlDB)

	saved, err := svc.SaveConfig(ctx, finance.GatewayConfig{
		OrgID:         "org_default",
		Provider:      "stripe",
		APIKey:        "sk_test_12345",
		WebhookSecret: "whsec_secret",
		IsEnabled:     true,
	})
	if err != nil {
		t.Fatalf("save config: %v", err)
	}
	if saved.APIKey != "********" || saved.WebhookSecret != "********" {
		t.Fatalf("expected secrets redacted, got api=%q wh=%q", saved.APIKey, saved.WebhookSecret)
	}

	// Preserve secrets when redacted placeholders are re-submitted
	updated, err := svc.SaveConfig(ctx, finance.GatewayConfig{
		OrgID:         "org_default",
		Provider:      "stripe",
		APIKey:        "********",
		WebhookSecret: "********",
		IsLive:        true,
		IsEnabled:     true,
	})
	if err != nil {
		t.Fatalf("update config: %v", err)
	}
	if !updated.IsLive {
		t.Fatal("expected is_live=true")
	}
	raw, err := svc.GetConfigRaw(ctx, "org_default", "stripe")
	if err != nil || raw.WebhookSecret != "whsec_secret" {
		t.Fatalf("expected secret preserved, got %+v err=%v", raw, err)
	}

	// Seed customer + invoice for checkout session
	_, err = sqlDB.Exec(`INSERT INTO customers (id, org_id, name, email) VALUES ('cust_1', 'org_default', 'Acme Co', 'acme@example.com')`)
	if err != nil {
		t.Fatalf("insert customer: %v", err)
	}
	_, err = sqlDB.Exec(`INSERT INTO invoices (id, org_id, invoice_number, customer_id, status, issue_date, due_date, subtotal, tax_amount, total_amount)
		VALUES ('inv_1', 'org_default', 'INV-2026-0001', 'cust_1', 'sent', '2026-11-01', '2026-12-01', 1000, 80, 1080)`)
	if err != nil {
		t.Fatalf("insert invoice: %v", err)
	}

	sess, err := svc.CreateCheckoutSession(ctx, "org_default", "inv_1", "stripe", "USD")
	if err != nil {
		t.Fatalf("create checkout: %v", err)
	}
	if sess.AmountCents != 108000 || sess.Status != "pending" {
		t.Fatalf("unexpected session: %+v", sess)
	}

	// Webhook idempotency
	if err := svc.MarkWebhookEventProcessed(ctx, "org_default", "stripe", "evt_abc", "checkout.session.completed", []byte(`{}`)); err != nil {
		t.Fatalf("first mark failed: %v", err)
	}
	if err := svc.MarkWebhookEventProcessed(ctx, "org_default", "stripe", "evt_abc", "checkout.session.completed", []byte(`{}`)); err != finance.ErrDuplicateWebhookEvent {
		t.Fatalf("expected ErrDuplicateWebhookEvent, got %v", err)
	}

	orgID, invID, err := svc.CompleteSessionBySessionID(ctx, sess.SessionID)
	if err != nil || orgID != "org_default" || invID != "inv_1" {
		t.Fatalf("complete session failed: org=%s inv=%s err=%v", orgID, invID, err)
	}
}

func TestPhase4B_MultiJurisdictionTaxEngine(t *testing.T) {
	sqlDB := initPhase4BTestDB(t, "tax_test.db")

	ctx := context.Background()
	eng := finance.NewTaxEngine(sqlDB)

	// 1. US-CA Sales Tax (8.25%)
	resCA, err := eng.Calculate(ctx, "org_default", finance.TaxCalculationRequest{
		SubtotalCents: 100000,
		CountryCode:   "US",
		RegionCode:    "CA",
		AsOfDate:      "2026-11-01",
	})
	if err != nil {
		t.Fatalf("US-CA tax calc: %v", err)
	}
	if resCA.TaxCents != 8250 || resCA.TotalCents != 108250 {
		t.Fatalf("unexpected US-CA tax: %+v", resCA)
	}

	// 2. EU-DE VAT standard (19%)
	resDE, err := eng.Calculate(ctx, "org_default", finance.TaxCalculationRequest{
		SubtotalCents: 100000,
		CountryCode:   "DE",
		AsOfDate:      "2026-11-01",
		IsB2B:         false,
	})
	if err != nil || resDE.TaxCents != 19000 || resDE.ReverseChargeApply {
		t.Fatalf("unexpected EU-DE B2C tax: %+v err=%v", resDE, err)
	}

	// 3. EU-DE B2B Reverse Charge (0%)
	resRC, err := eng.Calculate(ctx, "org_default", finance.TaxCalculationRequest{
		SubtotalCents: 100000,
		CountryCode:   "DE",
		SellerCountry: "FR",
		AsOfDate:      "2026-11-01",
		IsB2B:         true,
		CustomerVATID: "DE123456789",
	})
	if err != nil || resRC.TaxCents != 0 || !resRC.ReverseChargeApply {
		t.Fatalf("expected EU VAT reverse charge 0%%, got %+v err=%v", resRC, err)
	}

	// 4. IN-GST (18%)
	resIN, err := eng.Calculate(ctx, "org_default", finance.TaxCalculationRequest{
		SubtotalCents: 50000,
		CountryCode:   "IN",
		AsOfDate:      "2026-11-01",
	})
	if err != nil || resIN.TaxCents != 9000 {
		t.Fatalf("expected IN-GST 18%% (9000 cents), got %+v err=%v", resIN, err)
	}

	// 5. Effective-dated custom rule override
	_, err = eng.CreateRule(ctx, finance.TaxRule{
		OrgID:           "org_default",
		Name:            "California Special Rate 2027",
		TaxType:         "sales_tax",
		CountryCode:     "US",
		RegionCode:      "CA",
		RateBasisPoints: 900,
		EffectiveFrom:   "2027-01-01",
	})
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}
	resCA2027, err := eng.Calculate(ctx, "org_default", finance.TaxCalculationRequest{
		SubtotalCents: 100000,
		CountryCode:   "US",
		RegionCode:    "CA",
		AsOfDate:      "2027-01-15",
	})
	if err != nil || resCA2027.TaxCents != 9000 {
		t.Fatalf("expected 2027 CA rule 9%% (9000 cents), got %+v err=%v", resCA2027, err)
	}
}

func TestPhase4B_BankReconciliationParsersAndAutoMatch(t *testing.T) {
	csvData := "date,description,amount,reference\n2026-11-01,Wire INV-2026-0099,1500.00,WIRE99\n2026-11-02,AWS Hosting Charge,-250.00,AWS01\n"
	ofxData := `<OFX><BANKMSGSRSV1><STMTTRN><TRNTYPE>CREDIT<DTPOSTED>20261103<TRNAMT>750.50<FITID>FX1<NAME>Acme Client</STMTTRN></BANKMSGSRSV1></OFX>`
	qifData := "!Type:Bank\nD11/04/2026\nT-99.99\nPOffice Supplies\nN102\n^\n"

	cTxs, err := finance.ParseCSVStatement(csvData)
	if err != nil || len(cTxs) != 2 || cTxs[0].Direction != "credit" || cTxs[1].Direction != "debit" {
		t.Fatalf("CSV parse failed: %+v err=%v", cTxs, err)
	}
	oTxs, err := finance.ParseOFXStatement(ofxData)
	if err != nil || len(oTxs) != 1 || oTxs[0].AmountCents != 75050 {
		t.Fatalf("OFX parse failed: %+v err=%v", oTxs, err)
	}
	qTxs, err := finance.ParseQIFStatement(qifData)
	if err != nil || len(qTxs) != 1 || qTxs[0].AmountCents != 9999 || qTxs[0].Direction != "debit" {
		t.Fatalf("QIF parse failed: %+v err=%v", qTxs, err)
	}

	// Full DB import + AutoMatch
	sqlDB := initPhase4BTestDB(t, "recon_test.db")
	ctx := context.Background()

	_, _ = sqlDB.Exec(`INSERT INTO customers (id, org_id, name, email) VALUES ('cust_r', 'org_default', 'Recon Co', 'r@example.com')`)
	_, _ = sqlDB.Exec(`INSERT INTO invoices (id, org_id, invoice_number, customer_id, status, issue_date, due_date, subtotal, tax_amount, total_amount)
		VALUES ('inv_r', 'org_default', 'INV-2026-0099', 'cust_r', 'sent', '2026-11-01', '2026-12-01', 1500, 0, 1500)`)

	reconSvc := finance.NewReconciliationService(sqlDB)
	_, err = reconSvc.CreateRule(ctx, finance.ReconciliationRule{
		OrgID:             "org_default",
		Name:              "AWS Cloud Expense",
		Pattern:           "AWS Hosting",
		TargetAccountCode: "5100",
		Priority:          10,
	})
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}

	stmt, _, err := reconSvc.ImportStatement(ctx, "org_default", "1000", "nov.csv", "csv", csvData, "tester")
	if err != nil {
		t.Fatalf("import statement: %v", err)
	}
	matched, err := reconSvc.AutoMatch(ctx, "org_default", stmt.ID)
	if err != nil || matched != 2 {
		t.Fatalf("expected 2 auto-matched transactions, got %d err=%v", matched, err)
	}
}

func TestPhase4B_FiscalPeriodsLockAndYearEndClose(t *testing.T) {
	sqlDB := initPhase4BTestDB(t, "fiscal_test.db")
	ctx := context.Background()

	lgr := ledger.NewLedgerService(sqlDB)
	fSvc := finance.NewFiscalPeriodService(sqlDB)

	// 1. Post revenue & expense in 2026-Q1
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	_, err = lgr.PostJournalEntry(ctx, tx, ledger.JournalEntry{
		OrgID:      "org_default",
		SourceType: "invoice",
		SourceID:   "inv_fy1",
		Memo:       "Q1 Revenue",
		PostedAt:   time.Date(2026, 2, 15, 12, 0, 0, 0, time.UTC),
		CreatedBy:  "tester",
		Lines: []ledger.JournalLine{
			{AccountCode: ledger.AccountCash, EntryType: "debit", AmountCents: 100000},
			{AccountCode: ledger.AccountSalesRevenue, EntryType: "credit", AmountCents: 100000},
		},
	})
	if err != nil {
		t.Fatalf("post revenue: %v", err)
	}
	_, err = lgr.PostJournalEntry(ctx, tx, ledger.JournalEntry{
		OrgID:      "org_default",
		SourceType: "manual",
		SourceID:   "exp_fy1",
		Memo:       "Q1 Expense",
		PostedAt:   time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
		CreatedBy:  "tester",
		Lines: []ledger.JournalLine{
			{AccountCode: ledger.AccountOperatingExpense, EntryType: "debit", AmountCents: 40000},
			{AccountCode: ledger.AccountCash, EntryType: "credit", AmountCents: 40000},
		},
	})
	if err != nil {
		t.Fatalf("post expense: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// 2. Lock 2026-Q1 and verify backdated entry is blocked
	periods, err := fSvc.ListPeriods(ctx, "org_default")
	if err != nil {
		t.Fatalf("list periods: %v", err)
	}
	var q1ID string
	for _, p := range periods {
		if p.Name == "2026-Q1" {
			q1ID = p.ID
		}
	}
	if q1ID == "" {
		t.Fatal("seeded 2026-Q1 period not found")
	}
	if _, err := fSvc.LockPeriod(ctx, "org_default", q1ID, "admin"); err != nil {
		t.Fatalf("lock q1: %v", err)
	}

	tx2, _ := sqlDB.BeginTx(ctx, nil)
	_, err = lgr.PostJournalEntry(ctx, tx2, ledger.JournalEntry{
		OrgID:      "org_default",
		SourceType: "manual",
		SourceID:   "blocked_1",
		Memo:       "Backdated entry",
		PostedAt:   time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC),
		CreatedBy:  "tester",
		Lines: []ledger.JournalLine{
			{AccountCode: ledger.AccountCash, EntryType: "debit", AmountCents: 100},
			{AccountCode: ledger.AccountSalesRevenue, EntryType: "credit", AmountCents: 100},
		},
	})
	tx2.Rollback()
	if err == nil {
		t.Fatal("expected ErrPeriodLocked when posting to locked 2026-Q1")
	}

	// 3. Execute Year-End Close on 2026-Q1 (net income = 100000 - 40000 = 60000)
	res, err := fSvc.YearEndClose(ctx, "org_default", q1ID, "cfo")
	if err != nil {
		t.Fatalf("year-end close failed: %v", err)
	}
	if res.NetIncomeCents != 60000 || res.Period.Status != "closed" {
		t.Fatalf("unexpected close result: %+v", res)
	}

	// 4. Verify trial balance remains strictly balanced
	tb, err := lgr.GetTrialBalance(ctx, "org_default")
	if err != nil || !tb.IsBalanced {
		t.Fatalf("trial balance unbalanced after year-end close: %+v err=%v", tb, err)
	}
}
