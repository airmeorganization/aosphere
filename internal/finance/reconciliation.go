package finance

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type BankStatement struct {
	ID               string    `json:"id"`
	OrgID            string    `json:"org_id"`
	AccountCode      string    `json:"account_code"`
	Filename         string    `json:"filename"`
	Format           string    `json:"format"` // csv, ofx, qif
	TransactionCount int       `json:"transaction_count"`
	MatchedCount     int       `json:"matched_count"`
	UnmatchedCount   int       `json:"unmatched_count"`
	UploadedBy       string    `json:"uploaded_by"`
	CreatedAt        time.Time `json:"created_at"`
}

type BankTransaction struct {
	ID              string     `json:"id"`
	OrgID           string     `json:"org_id"`
	StatementID     string     `json:"statement_id"`
	AccountCode     string     `json:"account_code"`
	TxDate          string     `json:"tx_date"` // YYYY-MM-DD
	Description     string     `json:"description"`
	Reference       string     `json:"reference"`
	AmountCents     int64      `json:"amount_cents"`
	Direction       string     `json:"direction"`    // credit (inflow), debit (outflow)
	MatchStatus     string     `json:"match_status"` // unmatched, matched, ignored
	MatchedType     string     `json:"matched_type"` // invoice, purchase_order, rule, ledger_entry
	MatchedID       string     `json:"matched_id"`
	MatchedEntryID  string     `json:"matched_entry_id"`
	MatchConfidence float64    `json:"match_confidence"`
	CreatedAt       time.Time  `json:"created_at"`
	ReconciledAt    *time.Time `json:"reconciled_at,omitempty"`
}

type ReconciliationRule struct {
	ID                string    `json:"id"`
	OrgID             string    `json:"org_id"`
	Name              string    `json:"name"`
	Pattern           string    `json:"pattern"`
	MatchField        string    `json:"match_field"` // description, reference
	TargetAccountCode string    `json:"target_account_code"`
	Priority          int       `json:"priority"`
	IsActive          bool      `json:"is_active"`
	CreatedAt         time.Time `json:"created_at"`
}

type parsedBankTx struct {
	TxDate      string
	Description string
	Reference   string
	AmountCents int64
	Direction   string
}

// ParseCSVStatement parses standard CSV bank statements (headers: date, description, amount, [reference]).
func ParseCSVStatement(content string) ([]parsedBankTx, error) {
	reader := csv.NewReader(strings.NewReader(strings.TrimSpace(content)))
	reader.TrimLeadingSpace = true
	records, err := reader.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("invalid CSV: %w", err)
	}
	if len(records) < 2 {
		return nil, fmt.Errorf("CSV must contain header row and at least one transaction")
	}

	colDate, colDesc, colAmt, colRef := -1, -1, -1, -1
	for i, h := range records[0] {
		key := strings.ToLower(strings.TrimSpace(h))
		switch key {
		case "date", "tx_date", "transaction_date", "posted_date":
			colDate = i
		case "description", "memo", "payee", "name", "details":
			colDesc = i
		case "amount", "value", "total":
			colAmt = i
		case "reference", "ref", "check_number", "fitid":
			colRef = i
		}
	}
	if colDate < 0 || colAmt < 0 {
		return nil, fmt.Errorf("CSV must include 'date' and 'amount' columns")
	}

	var out []parsedBankTx
	for _, row := range records[1:] {
		if len(row) <= colDate || len(row) <= colAmt {
			continue
		}
		rawAmt := strings.ReplaceAll(strings.TrimSpace(row[colAmt]), ",", "")
		rawAmt = strings.ReplaceAll(rawAmt, "$", "")
		val, err := strconv.ParseFloat(rawAmt, 64)
		if err != nil || val == 0 {
			continue
		}
		direction := "credit"
		if val < 0 {
			direction = "debit"
			val = -val
		}
		desc := ""
		if colDesc >= 0 && colDesc < len(row) {
			desc = strings.TrimSpace(row[colDesc])
		}
		ref := ""
		if colRef >= 0 && colRef < len(row) {
			ref = strings.TrimSpace(row[colRef])
		}
		out = append(out, parsedBankTx{
			TxDate:      normalizeStatementDate(strings.TrimSpace(row[colDate])),
			Description: desc,
			Reference:   ref,
			AmountCents: int64(math.Round(val * 100.0)),
			Direction:   direction,
		})
	}
	return out, nil
}

// ParseOFXStatement parses OFX/QFX SGML/XML `<STMTTRN>` transaction blocks.
func ParseOFXStatement(content string) ([]parsedBankTx, error) {
	blockRe := regexp.MustCompile(`(?is)<STMTTRN>(.*?)</STMTTRN>`)
	blocks := blockRe.FindAllStringSubmatch(content, -1)
	if len(blocks) == 0 {
		return nil, fmt.Errorf("no <STMTTRN> blocks found in OFX statement")
	}

	extractTag := func(block, tag string) string {
		re := regexp.MustCompile(`(?im)<` + tag + `>\s*([^\r\n<]+)`)
		m := re.FindStringSubmatch(block)
		if len(m) > 1 {
			return strings.TrimSpace(m[1])
		}
		return ""
	}

	var out []parsedBankTx
	for _, b := range blocks {
		body := b[1]
		amtStr := strings.ReplaceAll(extractTag(body, "TRNAMT"), ",", "")
		val, err := strconv.ParseFloat(amtStr, 64)
		if err != nil || val == 0 {
			continue
		}
		direction := "credit"
		if val < 0 {
			direction = "debit"
			val = -val
		}
		dt := extractTag(body, "DTPOSTED")
		if len(dt) >= 8 {
			dt = dt[:4] + "-" + dt[4:6] + "-" + dt[6:8]
		}
		name := extractTag(body, "NAME")
		memo := extractTag(body, "MEMO")
		desc := name
		if memo != "" && memo != name {
			if desc != "" {
				desc += " - " + memo
			} else {
				desc = memo
			}
		}
		out = append(out, parsedBankTx{
			TxDate:      normalizeStatementDate(dt),
			Description: desc,
			Reference:   extractTag(body, "FITID"),
			AmountCents: int64(math.Round(val * 100.0)),
			Direction:   direction,
		})
	}
	return out, nil
}

// ParseQIFStatement parses Quicken Interchange Format (`!Type:Bank`) records.
func ParseQIFStatement(content string) ([]parsedBankTx, error) {
	lines := strings.Split(content, "\n")
	var out []parsedBankTx
	var cur parsedBankTx
	hasData := false

	flush := func() {
		if hasData && cur.AmountCents > 0 {
			out = append(out, cur)
		}
		cur = parsedBankTx{}
		hasData = false
	}

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "!") {
			continue
		}
		if line == "^" {
			flush()
			continue
		}
		prefix := line[:1]
		val := strings.TrimSpace(line[1:])
		switch prefix {
		case "D":
			cur.TxDate = normalizeStatementDate(val)
			hasData = true
		case "T":
			amtStr := strings.ReplaceAll(strings.ReplaceAll(val, ",", ""), "$", "")
			if f, err := strconv.ParseFloat(amtStr, 64); err == nil && f != 0 {
				if f < 0 {
					cur.Direction = "debit"
					f = -f
				} else {
					cur.Direction = "credit"
				}
				cur.AmountCents = int64(math.Round(f * 100.0))
				hasData = true
			}
		case "P":
			cur.Description = val
			hasData = true
		case "M":
			if cur.Description != "" {
				cur.Description += " - " + val
			} else {
				cur.Description = val
			}
		case "N":
			cur.Reference = val
		}
	}
	flush()
	if len(out) == 0 {
		return nil, fmt.Errorf("no valid transactions found in QIF statement")
	}
	return out, nil
}

func normalizeStatementDate(raw string) string {
	layouts := []string{"2006-01-02", "01/02/2006", "1/2/2006", "2006/01/02", "01/02/06", "02-01-2006"}
	for _, l := range layouts {
		if t, err := time.Parse(l, raw); err == nil {
			return t.Format("2006-01-02")
		}
	}
	if len(raw) >= 10 {
		return raw[:10]
	}
	return time.Now().UTC().Format("2006-01-02")
}

// ReconciliationService handles bank statement imports and automated ledger matching
type ReconciliationService struct {
	db *sql.DB
}

func NewReconciliationService(db *sql.DB) *ReconciliationService {
	return &ReconciliationService{db: db}
}

func (r *ReconciliationService) ImportStatement(ctx context.Context, orgID, accountCode, filename, format, content, uploadedBy string) (*BankStatement, []BankTransaction, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	if accountCode == "" {
		accountCode = "1000"
	}
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		lower := strings.ToLower(filename)
		switch {
		case strings.HasSuffix(lower, ".ofx") || strings.HasSuffix(lower, ".qfx"):
			format = "ofx"
		case strings.HasSuffix(lower, ".qif"):
			format = "qif"
		default:
			format = "csv"
		}
	}

	var parsed []parsedBankTx
	var err error
	switch format {
	case "csv":
		parsed, err = ParseCSVStatement(content)
	case "ofx":
		parsed, err = ParseOFXStatement(content)
	case "qif":
		parsed, err = ParseQIFStatement(content)
	default:
		return nil, nil, fmt.Errorf("unsupported statement format %q: must be csv, ofx, or qif", format)
	}
	if err != nil {
		return nil, nil, err
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	stmtID := "bstmt_" + uuid.New().String()[:8]
	now := time.Now().UTC()
	if uploadedBy == "" {
		uploadedBy = "system"
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO bank_statements (id, org_id, account_code, filename, format, transaction_count, matched_count, unmatched_count, uploaded_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		stmtID, orgID, accountCode, filename, format, len(parsed), len(parsed), uploadedBy, now)
	if err != nil {
		return nil, nil, err
	}

	saved := make([]BankTransaction, 0, len(parsed))
	for _, p := range parsed {
		txID := "btx_" + uuid.New().String()[:8]
		_, err = tx.ExecContext(ctx, `
			INSERT INTO bank_transactions (id, org_id, statement_id, account_code, tx_date, description, reference, amount_cents, direction, match_status, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'unmatched', ?)`,
			txID, orgID, stmtID, accountCode, p.TxDate, p.Description, p.Reference, p.AmountCents, p.Direction, now)
		if err != nil {
			return nil, nil, err
		}
		saved = append(saved, BankTransaction{
			ID:          txID,
			OrgID:       orgID,
			StatementID: stmtID,
			AccountCode: accountCode,
			TxDate:      p.TxDate,
			Description: p.Description,
			Reference:   p.Reference,
			AmountCents: p.AmountCents,
			Direction:   p.Direction,
			MatchStatus: "unmatched",
			CreatedAt:   now,
		})
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}

	return &BankStatement{
		ID:               stmtID,
		OrgID:            orgID,
		AccountCode:      accountCode,
		Filename:         filename,
		Format:           format,
		TransactionCount: len(saved),
		MatchedCount:     0,
		UnmatchedCount:   len(saved),
		UploadedBy:       uploadedBy,
		CreatedAt:        now,
	}, saved, nil
}

// AutoMatch runs rule-based matching against open invoices, purchase orders, and custom reconciliation rules.
func (r *ReconciliationService) AutoMatch(ctx context.Context, orgID, statementID string) (int, error) {
	if orgID == "" {
		orgID = "org_default"
	}

	rules, _ := r.ListRules(ctx, orgID)

	query := `SELECT id, statement_id, tx_date, description, reference, amount_cents, direction
		FROM bank_transactions WHERE org_id = ? AND match_status = 'unmatched'`
	args := []interface{}{orgID}
	if statementID != "" {
		query += ` AND statement_id = ?`
		args = append(args, statementID)
	}

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	type unmatchedRow struct {
		id, stmtID, txDate, desc, ref, direction string
		amountCents                              int64
	}
	var items []unmatchedRow
	for rows.Next() {
		var u unmatchedRow
		if err := rows.Scan(&u.id, &u.stmtID, &u.txDate, &u.desc, &u.ref, &u.amountCents, &u.direction); err == nil {
			items = append(items, u)
		}
	}
	rows.Close()

	matchedCount := 0
	affectedStatements := map[string]bool{}
	now := time.Now().UTC()

	for _, item := range items {
		var mType, mID string
		var conf float64

		// 1. Try custom reconciliation rules first (sorted by priority ASC)
		for _, rule := range rules {
			if !rule.IsActive {
				continue
			}
			haystack := item.desc
			if rule.MatchField == "reference" {
				haystack = item.ref
			}
			if strings.Contains(strings.ToLower(haystack), strings.ToLower(rule.Pattern)) {
				mType = "rule"
				mID = rule.ID
				conf = 0.90
				break
			}
		}

		// 2. Match inflows (credit) against invoices (reference match or exact amount match)
		if mType == "" && item.direction == "credit" {
			amountDollars := CentsToDollars(item.amountCents)
			var invID, invNum string
			// Exact amount match on sent/overdue/paid invoice
			err := r.db.QueryRowContext(ctx, `
				SELECT id, invoice_number FROM invoices
				WHERE org_id = ? AND ABS(total_amount - ?) < 0.01
				ORDER BY (CASE WHEN status IN ('sent', 'overdue') THEN 0 ELSE 1 END) ASC, created_at DESC LIMIT 1`,
				orgID, amountDollars).Scan(&invID, &invNum)
			if err == nil && invID != "" {
				mType = "invoice"
				mID = invID
				if strings.Contains(strings.ToUpper(item.desc+" "+item.ref), strings.ToUpper(invNum)) {
					conf = 0.99
				} else {
					conf = 0.85
				}
			}
		}

		// 3. Match outflows (debit) against purchase orders
		if mType == "" && item.direction == "debit" {
			amountDollars := CentsToDollars(item.amountCents)
			var poID, poNum string
			err := r.db.QueryRowContext(ctx, `
				SELECT id, po_number FROM purchase_orders
				WHERE org_id = ? AND ABS(total_amount - ?) < 0.01
				ORDER BY created_at DESC LIMIT 1`,
				orgID, amountDollars).Scan(&poID, &poNum)
			if err == nil && poID != "" {
				mType = "purchase_order"
				mID = poID
				if strings.Contains(strings.ToUpper(item.desc+" "+item.ref), strings.ToUpper(poNum)) {
					conf = 0.99
				} else {
					conf = 0.80
				}
			}
		}

		if mType != "" {
			_, err := r.db.ExecContext(ctx, `
				UPDATE bank_transactions
				SET match_status = 'matched', matched_type = ?, matched_id = ?, match_confidence = ?, reconciled_at = ?
				WHERE id = ? AND org_id = ?`,
				mType, mID, conf, now, item.id, orgID)
			if err == nil {
				matchedCount++
				affectedStatements[item.stmtID] = true
			}
		}
	}

	for stmtID := range affectedStatements {
		r.refreshStatementCounts(ctx, orgID, stmtID)
	}
	return matchedCount, nil
}

func (r *ReconciliationService) ManualMatch(ctx context.Context, orgID, txID, matchType, matchID, status string) error {
	if orgID == "" {
		orgID = "org_default"
	}
	if status == "" {
		status = "matched"
	}
	if status != "matched" && status != "unmatched" && status != "ignored" {
		return fmt.Errorf("invalid status %q", status)
	}

	var stmtID string
	err := r.db.QueryRowContext(ctx, `SELECT statement_id FROM bank_transactions WHERE id = ? AND org_id = ?`, txID, orgID).Scan(&stmtID)
	if err != nil {
		return fmt.Errorf("bank transaction not found: %w", err)
	}

	var recAt interface{}
	conf := 0.0
	if status == "matched" {
		recAt = time.Now().UTC()
		conf = 1.0
	} else {
		matchType = ""
		matchID = ""
	}
	_, err = r.db.ExecContext(ctx, `
		UPDATE bank_transactions SET match_status = ?, matched_type = ?, matched_id = ?, match_confidence = ?, reconciled_at = ?
		WHERE id = ? AND org_id = ?`,
		status, matchType, matchID, conf, recAt, txID, orgID)
	if err != nil {
		return err
	}
	r.refreshStatementCounts(ctx, orgID, stmtID)
	return nil
}

func (r *ReconciliationService) refreshStatementCounts(ctx context.Context, orgID, stmtID string) {
	var total, matched int
	_ = r.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN match_status IN ('matched','ignored') THEN 1 ELSE 0 END), 0)
		FROM bank_transactions WHERE org_id = ? AND statement_id = ?`, orgID, stmtID).Scan(&total, &matched)
	_, _ = r.db.ExecContext(ctx, `UPDATE bank_statements SET transaction_count = ?, matched_count = ?, unmatched_count = ? WHERE id = ? AND org_id = ?`,
		total, matched, total-matched, stmtID, orgID)
}

func (r *ReconciliationService) ListStatements(ctx context.Context, orgID string) ([]BankStatement, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, org_id, account_code, filename, format, transaction_count, matched_count, unmatched_count, uploaded_by, created_at
		FROM bank_statements WHERE org_id = ? ORDER BY created_at DESC LIMIT 100`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make([]BankStatement, 0)
	for rows.Next() {
		var s BankStatement
		if err := rows.Scan(&s.ID, &s.OrgID, &s.AccountCode, &s.Filename, &s.Format,
			&s.TransactionCount, &s.MatchedCount, &s.UnmatchedCount, &s.UploadedBy, &s.CreatedAt); err != nil {
			return nil, err
		}
		res = append(res, s)
	}
	return res, nil
}

func (r *ReconciliationService) ListTransactions(ctx context.Context, orgID, statementID, status string) ([]BankTransaction, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	query := `SELECT id, org_id, statement_id, account_code, tx_date, description, reference, amount_cents, direction,
		match_status, matched_type, matched_id, matched_entry_id, match_confidence, created_at, reconciled_at
		FROM bank_transactions WHERE org_id = ?`
	args := []interface{}{orgID}
	if statementID != "" {
		query += ` AND statement_id = ?`
		args = append(args, statementID)
	}
	if status != "" {
		query += ` AND match_status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY tx_date DESC, created_at DESC LIMIT 200`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make([]BankTransaction, 0)
	for rows.Next() {
		var t BankTransaction
		var rec sql.NullTime
		if err := rows.Scan(&t.ID, &t.OrgID, &t.StatementID, &t.AccountCode, &t.TxDate, &t.Description,
			&t.Reference, &t.AmountCents, &t.Direction, &t.MatchStatus, &t.MatchedType, &t.MatchedID,
			&t.MatchedEntryID, &t.MatchConfidence, &t.CreatedAt, &rec); err != nil {
			return nil, err
		}
		if rec.Valid {
			tm := rec.Time
			t.ReconciledAt = &tm
		}
		res = append(res, t)
	}
	return res, nil
}

func (r *ReconciliationService) ListRules(ctx context.Context, orgID string) ([]ReconciliationRule, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, org_id, name, pattern, match_field, target_account_code, priority, is_active, created_at
		FROM reconciliation_rules WHERE org_id = ? ORDER BY priority ASC, created_at ASC`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make([]ReconciliationRule, 0)
	for rows.Next() {
		var rl ReconciliationRule
		if err := rows.Scan(&rl.ID, &rl.OrgID, &rl.Name, &rl.Pattern, &rl.MatchField,
			&rl.TargetAccountCode, &rl.Priority, &rl.IsActive, &rl.CreatedAt); err != nil {
			return nil, err
		}
		res = append(res, rl)
	}
	return res, nil
}

func (r *ReconciliationService) CreateRule(ctx context.Context, rule ReconciliationRule) (*ReconciliationRule, error) {
	if rule.OrgID == "" {
		rule.OrgID = "org_default"
	}
	if strings.TrimSpace(rule.Name) == "" || strings.TrimSpace(rule.Pattern) == "" || strings.TrimSpace(rule.TargetAccountCode) == "" {
		return nil, fmt.Errorf("name, pattern, and target_account_code are required")
	}
	if rule.MatchField == "" {
		rule.MatchField = "description"
	}
	if rule.Priority <= 0 {
		rule.Priority = 100
	}
	rule.ID = "rr_" + uuid.New().String()[:8]
	rule.IsActive = true
	rule.CreatedAt = time.Now().UTC()

	_, err := r.db.ExecContext(ctx, `
		INSERT INTO reconciliation_rules (id, org_id, name, pattern, match_field, target_account_code, priority, is_active, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rule.ID, rule.OrgID, rule.Name, rule.Pattern, rule.MatchField, rule.TargetAccountCode, rule.Priority, rule.IsActive, rule.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &rule, nil
}
