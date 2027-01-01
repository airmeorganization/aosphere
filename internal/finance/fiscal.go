package finance

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type FiscalPeriod struct {
	ID             string     `json:"id"`
	OrgID          string     `json:"org_id"`
	Name           string     `json:"name"`
	PeriodType     string     `json:"period_type"` // month, quarter, year
	StartDate      string     `json:"start_date"`  // YYYY-MM-DD
	EndDate        string     `json:"end_date"`    // YYYY-MM-DD
	Status         string     `json:"status"`      // open, locked, closed
	LockedBy       string     `json:"locked_by"`
	LockedAt       *time.Time `json:"locked_at,omitempty"`
	ClosingEntryID string     `json:"closing_entry_id"`
	CreatedAt      time.Time  `json:"created_at"`
}

type YearEndCloseResult struct {
	Period            FiscalPeriod `json:"period"`
	ClosingEntryID    string       `json:"closing_entry_id"`
	ClosingEntryNum   string       `json:"closing_entry_number"`
	RevenueClosedCent int64        `json:"revenue_closed_cents"`
	ExpenseClosedCent int64        `json:"expense_closed_cents"`
	NetIncomeCents    int64        `json:"net_income_cents"`
	LinesCount        int          `json:"lines_count"`
}

type FiscalPeriodService struct {
	db *sql.DB
}

func NewFiscalPeriodService(db *sql.DB) *FiscalPeriodService {
	return &FiscalPeriodService{db: db}
}

func (f *FiscalPeriodService) ListPeriods(ctx context.Context, orgID string) ([]FiscalPeriod, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	rows, err := f.db.QueryContext(ctx, `
		SELECT id, org_id, name, period_type, start_date, end_date, status, locked_by, locked_at, closing_entry_id, created_at
		FROM fiscal_periods WHERE org_id = ? ORDER BY start_date DESC, name ASC`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make([]FiscalPeriod, 0)
	for rows.Next() {
		var p FiscalPeriod
		var lockedAt sql.NullTime
		if err := rows.Scan(&p.ID, &p.OrgID, &p.Name, &p.PeriodType, &p.StartDate, &p.EndDate,
			&p.Status, &p.LockedBy, &lockedAt, &p.ClosingEntryID, &p.CreatedAt); err != nil {
			return nil, err
		}
		if lockedAt.Valid {
			t := lockedAt.Time
			p.LockedAt = &t
		}
		res = append(res, p)
	}
	return res, nil
}

func (f *FiscalPeriodService) CreatePeriod(ctx context.Context, p FiscalPeriod) (*FiscalPeriod, error) {
	if p.OrgID == "" {
		p.OrgID = "org_default"
	}
	if p.Name == "" || p.StartDate == "" || p.EndDate == "" {
		return nil, fmt.Errorf("name, start_date, and end_date are required")
	}
	if p.EndDate < p.StartDate {
		return nil, fmt.Errorf("end_date must be on or after start_date")
	}
	if p.PeriodType == "" {
		p.PeriodType = "quarter"
	}
	p.ID = "fp_" + uuid.New().String()[:8]
	p.Status = "open"
	p.CreatedAt = time.Now().UTC()

	_, err := f.db.ExecContext(ctx, `
		INSERT INTO fiscal_periods (id, org_id, name, period_type, start_date, end_date, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'open', ?)`,
		p.ID, p.OrgID, p.Name, p.PeriodType, p.StartDate, p.EndDate, p.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (f *FiscalPeriodService) LockPeriod(ctx context.Context, orgID, periodID, actor string) (*FiscalPeriod, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	var currentStatus string
	err := f.db.QueryRowContext(ctx, `SELECT status FROM fiscal_periods WHERE id = ? AND org_id = ?`, periodID, orgID).Scan(&currentStatus)
	if err != nil {
		return nil, fmt.Errorf("fiscal period not found: %w", err)
	}
	if currentStatus == "closed" {
		return nil, fmt.Errorf("period is already permanently closed")
	}
	now := time.Now().UTC()
	_, err = f.db.ExecContext(ctx, `UPDATE fiscal_periods SET status = 'locked', locked_by = ?, locked_at = ? WHERE id = ? AND org_id = ?`,
		actor, now, periodID, orgID)
	if err != nil {
		return nil, err
	}
	return f.getByID(ctx, orgID, periodID)
}

func (f *FiscalPeriodService) ReopenPeriod(ctx context.Context, orgID, periodID string) (*FiscalPeriod, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	var currentStatus string
	err := f.db.QueryRowContext(ctx, `SELECT status FROM fiscal_periods WHERE id = ? AND org_id = ?`, periodID, orgID).Scan(&currentStatus)
	if err != nil {
		return nil, fmt.Errorf("fiscal period not found: %w", err)
	}
	if currentStatus == "closed" {
		return nil, fmt.Errorf("cannot reopen a year-end closed period")
	}
	_, err = f.db.ExecContext(ctx, `UPDATE fiscal_periods SET status = 'open', locked_by = '', locked_at = NULL WHERE id = ? AND org_id = ?`,
		periodID, orgID)
	if err != nil {
		return nil, err
	}
	return f.getByID(ctx, orgID, periodID)
}

// YearEndClose zeroes out all Revenue & Expense account balances within the period range into Retained Earnings (3000).
// Creates a balanced double-entry journal entry with source_type = 'year_end_close' and marks the period 'closed'.
func (f *FiscalPeriodService) YearEndClose(ctx context.Context, orgID, periodID, actor string) (*YearEndCloseResult, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	if actor == "" {
		actor = "system"
	}

	period, err := f.getByID(ctx, orgID, periodID)
	if err != nil {
		return nil, err
	}
	if period.Status == "closed" {
		return nil, fmt.Errorf("fiscal period %s is already closed", period.Name)
	}

	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Find Retained Earnings (3000) account ID
	var retainedID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM accounts WHERE org_id = ? AND code = '3000' AND is_active = 1`, orgID).Scan(&retainedID)
	if err != nil {
		return nil, fmt.Errorf("retained earnings account 3000 not found: %w", err)
	}

	// Compute net balance per revenue and expense account inside the period
	rows, err := tx.QueryContext(ctx, `
		SELECT a.id, a.code, a.name, a.type,
			COALESCE(SUM(CASE WHEN jl.entry_type = 'debit' THEN jl.amount_cents ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN jl.entry_type = 'credit' THEN jl.amount_cents ELSE 0 END), 0)
		FROM accounts a
		INNER JOIN journal_lines jl ON a.id = jl.account_id AND jl.org_id = a.org_id
		INNER JOIN journal_entries je ON jl.entry_id = je.id AND je.status = 'posted'
		WHERE a.org_id = ? AND a.type IN ('revenue', 'expense')
			AND je.source_type != 'year_end_close'
			AND substr(je.posted_at, 1, 10) >= ?
			AND substr(je.posted_at, 1, 10) <= ?
		GROUP BY a.id, a.code, a.name, a.type
		ORDER BY a.code ASC`, orgID, period.StartDate, period.EndDate)
	if err != nil {
		return nil, err
	}

	type closingLine struct {
		accountID   string
		code        string
		entryType   string
		amountCents int64
		desc        string
	}
	var lines []closingLine
	var revenueClosed, expenseClosed int64

	for rows.Next() {
		var accID, code, name, accType string
		var debits, credits int64
		if err := rows.Scan(&accID, &code, &name, &accType, &debits, &credits); err != nil {
			rows.Close()
			return nil, err
		}
		if accType == "revenue" {
			netCredit := credits - debits
			if netCredit > 0 {
				lines = append(lines, closingLine{accID, code, "debit", netCredit, fmt.Sprintf("Close revenue %s (%s) for %s", code, name, period.Name)})
				revenueClosed += netCredit
			} else if netCredit < 0 {
				lines = append(lines, closingLine{accID, code, "credit", -netCredit, fmt.Sprintf("Close negative revenue %s (%s) for %s", code, name, period.Name)})
				revenueClosed += netCredit
			}
		} else if accType == "expense" {
			netDebit := debits - credits
			if netDebit > 0 {
				lines = append(lines, closingLine{accID, code, "credit", netDebit, fmt.Sprintf("Close expense %s (%s) for %s", code, name, period.Name)})
				expenseClosed += netDebit
			} else if netDebit < 0 {
				lines = append(lines, closingLine{accID, code, "debit", -netDebit, fmt.Sprintf("Close negative expense %s (%s) for %s", code, name, period.Name)})
				expenseClosed += netDebit
			}
		}
	}
	rows.Close()

	netIncome := revenueClosed - expenseClosed
	if netIncome > 0 {
		lines = append(lines, closingLine{retainedID, "3000", "credit", netIncome, fmt.Sprintf("Retained Earnings net profit transfer for %s", period.Name)})
	} else if netIncome < 0 {
		lines = append(lines, closingLine{retainedID, "3000", "debit", -netIncome, fmt.Sprintf("Retained Earnings net loss transfer for %s", period.Name)})
	}

	var closingEntryID, closingEntryNum string
	if len(lines) >= 2 {
		closingEntryNum, err = GenerateSequenceNumber(ctx, tx, orgID, "JE")
		if err != nil {
			closingEntryNum = fmt.Sprintf("JE-CLOSE-%d", time.Now().Unix())
		}
		closingEntryID = "je_" + uuid.New().String()[:8]
		now := time.Now().UTC()

		_, err = tx.ExecContext(ctx, `
			INSERT INTO journal_entries (id, org_id, entry_number, source_type, source_id, memo, status, posted_at, created_by, created_at)
			VALUES (?, ?, ?, 'year_end_close', ?, ?, 'posted', ?, ?, ?)`,
			closingEntryID, orgID, closingEntryNum, period.ID,
			fmt.Sprintf("Year-End Closing Entry for %s (Net Income: %s)", period.Name, FormatUSD(netIncome)),
			period.EndDate+"T23:59:59Z", actor, now)
		if err != nil {
			return nil, err
		}

		for _, l := range lines {
			lineID := "jl_" + uuid.New().String()[:8]
			_, err = tx.ExecContext(ctx, `
				INSERT INTO journal_lines (id, org_id, entry_id, account_id, entry_type, amount_cents, description, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				lineID, orgID, closingEntryID, l.accountID, l.entryType, l.amountCents, l.desc, now)
			if err != nil {
				return nil, err
			}
		}
	}

	now := time.Now().UTC()
	_, err = tx.ExecContext(ctx, `
		UPDATE fiscal_periods SET status = 'closed', locked_by = ?, locked_at = ?, closing_entry_id = ?
		WHERE id = ? AND org_id = ?`,
		actor, now, closingEntryID, period.ID, orgID)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	updated, err := f.getByID(ctx, orgID, period.ID)
	if err != nil {
		return nil, err
	}

	return &YearEndCloseResult{
		Period:            *updated,
		ClosingEntryID:    closingEntryID,
		ClosingEntryNum:   closingEntryNum,
		RevenueClosedCent: revenueClosed,
		ExpenseClosedCent: expenseClosed,
		NetIncomeCents:    netIncome,
		LinesCount:        len(lines),
	}, nil
}

func (f *FiscalPeriodService) getByID(ctx context.Context, orgID, periodID string) (*FiscalPeriod, error) {
	var p FiscalPeriod
	var lockedAt sql.NullTime
	err := f.db.QueryRowContext(ctx, `
		SELECT id, org_id, name, period_type, start_date, end_date, status, locked_by, locked_at, closing_entry_id, created_at
		FROM fiscal_periods WHERE id = ? AND org_id = ?`, periodID, orgID).Scan(
		&p.ID, &p.OrgID, &p.Name, &p.PeriodType, &p.StartDate, &p.EndDate,
		&p.Status, &p.LockedBy, &lockedAt, &p.ClosingEntryID, &p.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("fiscal period not found: %w", err)
	}
	if lockedAt.Valid {
		t := lockedAt.Time
		p.LockedAt = &t
	}
	return &p, nil
}
