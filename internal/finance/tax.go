package finance

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// TaxRule represents a multi-jurisdiction, effective-dated tax rate rule
type TaxRule struct {
	ID               string    `json:"id"`
	OrgID            string    `json:"org_id"`
	JurisdictionCode string    `json:"jurisdiction_code"`
	Name             string    `json:"name"`
	TaxType          string    `json:"tax_type"` // sales_tax, vat, gst, hst
	CountryCode      string    `json:"country_code"`
	RegionCode       string    `json:"region_code"`
	RateBasisPoints  int64     `json:"rate_basis_points"` // e.g., 825 = 8.25%
	RatePercent      float64   `json:"rate_percent"`
	ReverseChargeB2B bool      `json:"reverse_charge_b2b"`
	EffectiveFrom    string    `json:"effective_from"` // YYYY-MM-DD
	EffectiveTo      string    `json:"effective_to"`   // YYYY-MM-DD or empty
	IsActive         bool      `json:"is_active"`
	CreatedAt        time.Time `json:"created_at"`
}

// TaxCalculationRequest defines inputs for automatic jurisdiction tax lookup
type TaxCalculationRequest struct {
	SubtotalCents int64  `json:"subtotal_cents"`
	CountryCode   string `json:"country_code"`
	RegionCode    string `json:"region_code"`
	AsOfDate      string `json:"as_of_date"` // YYYY-MM-DD; defaults to today
	IsB2B         bool   `json:"is_b2b"`
	CustomerVATID string `json:"customer_vat_id"`
	SellerCountry string `json:"seller_country"`
}

// TaxCalculationResult contains the computed tax breakdown
type TaxCalculationResult struct {
	RuleID             string  `json:"rule_id"`
	JurisdictionCode   string  `json:"jurisdiction_code"`
	JurisdictionName   string  `json:"jurisdiction_name"`
	TaxType            string  `json:"tax_type"`
	RateBasisPoints    int64   `json:"rate_basis_points"`
	RatePercent        float64 `json:"rate_percent"`
	SubtotalCents      int64   `json:"subtotal_cents"`
	TaxCents           int64   `json:"tax_cents"`
	TotalCents         int64   `json:"total_cents"`
	ReverseChargeApply bool    `json:"reverse_charge_applied"`
	Note               string  `json:"note"`
}

type TaxEngine struct {
	db *sql.DB
}

func NewTaxEngine(db *sql.DB) *TaxEngine {
	return &TaxEngine{db: db}
}

var euCountries = map[string]bool{
	"AT": true, "BE": true, "BG": true, "HR": true, "CY": true, "CZ": true, "DK": true,
	"EE": true, "FI": true, "FR": true, "DE": true, "GR": true, "HU": true, "IE": true,
	"IT": true, "LV": true, "LT": true, "LU": true, "MT": true, "NL": true, "PL": true,
	"PT": true, "RO": true, "SK": true, "SI": true, "ES": true, "SE": true,
}

func (t *TaxEngine) ListRules(ctx context.Context, orgID string) ([]TaxRule, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	rows, err := t.db.QueryContext(ctx, `
		SELECT id, org_id, jurisdiction_code, name, tax_type, country_code, region_code, rate_basis_points,
			reverse_charge_b2b, effective_from, effective_to, is_active, created_at
		FROM tax_rules WHERE org_id = ?
		ORDER BY country_code ASC, region_code ASC, effective_from DESC`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	rules := make([]TaxRule, 0)
	for rows.Next() {
		var r TaxRule
		if err := rows.Scan(&r.ID, &r.OrgID, &r.JurisdictionCode, &r.Name, &r.TaxType,
			&r.CountryCode, &r.RegionCode, &r.RateBasisPoints, &r.ReverseChargeB2B,
			&r.EffectiveFrom, &r.EffectiveTo, &r.IsActive, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.RatePercent = float64(r.RateBasisPoints) / 100.0
		rules = append(rules, r)
	}
	return rules, nil
}

func (t *TaxEngine) CreateRule(ctx context.Context, rule TaxRule) (*TaxRule, error) {
	if rule.OrgID == "" {
		rule.OrgID = "org_default"
	}
	rule.CountryCode = strings.ToUpper(strings.TrimSpace(rule.CountryCode))
	rule.RegionCode = strings.ToUpper(strings.TrimSpace(rule.RegionCode))
	rule.TaxType = strings.ToLower(strings.TrimSpace(rule.TaxType))
	if rule.CountryCode == "" || rule.Name == "" {
		return nil, fmt.Errorf("country_code and name are required")
	}
	if rule.TaxType != "sales_tax" && rule.TaxType != "vat" && rule.TaxType != "gst" && rule.TaxType != "hst" {
		return nil, fmt.Errorf("tax_type must be one of: sales_tax, vat, gst, hst")
	}
	if rule.RateBasisPoints < 0 || rule.RateBasisPoints > 10000 {
		return nil, fmt.Errorf("rate_basis_points must be between 0 and 10000")
	}
	if rule.JurisdictionCode == "" {
		if rule.RegionCode != "" {
			rule.JurisdictionCode = rule.CountryCode + "-" + rule.RegionCode
		} else {
			rule.JurisdictionCode = rule.CountryCode + "-" + strings.ToUpper(rule.TaxType)
		}
	}
	if rule.EffectiveFrom == "" {
		rule.EffectiveFrom = time.Now().UTC().Format("2006-01-02")
	}
	rule.ID = "tax_" + uuid.New().String()[:8]
	rule.IsActive = true
	rule.CreatedAt = time.Now().UTC()
	rule.RatePercent = float64(rule.RateBasisPoints) / 100.0

	_, err := t.db.ExecContext(ctx, `
		INSERT INTO tax_rules (id, org_id, jurisdiction_code, name, tax_type, country_code, region_code, rate_basis_points, reverse_charge_b2b, effective_from, effective_to, is_active, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rule.ID, rule.OrgID, rule.JurisdictionCode, rule.Name, rule.TaxType,
		rule.CountryCode, rule.RegionCode, rule.RateBasisPoints, rule.ReverseChargeB2B,
		rule.EffectiveFrom, rule.EffectiveTo, rule.IsActive, rule.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &rule, nil
}

// Calculate finds the best matching effective-dated tax rule and computes integer-cent tax.
func (t *TaxEngine) Calculate(ctx context.Context, orgID string, req TaxCalculationRequest) (*TaxCalculationResult, error) {
	if orgID == "" {
		orgID = "org_default"
	}
	country := strings.ToUpper(strings.TrimSpace(req.CountryCode))
	region := strings.ToUpper(strings.TrimSpace(req.RegionCode))
	sellerCountry := strings.ToUpper(strings.TrimSpace(req.SellerCountry))
	asOf := strings.TrimSpace(req.AsOfDate)
	if asOf == "" {
		asOf = time.Now().UTC().Format("2006-01-02")
	}

	// Lookup exact country+region first, then fallback to country-wide rule
	var rule TaxRule
	query := `
		SELECT id, org_id, jurisdiction_code, name, tax_type, country_code, region_code, rate_basis_points,
			reverse_charge_b2b, effective_from, effective_to, is_active, created_at
		FROM tax_rules
		WHERE org_id = ? AND is_active = 1 AND country_code = ?
			AND (region_code = ? OR region_code = '')
			AND effective_from <= ?
			AND (effective_to = '' OR effective_to >= ?)
		ORDER BY (CASE WHEN region_code = ? AND region_code != '' THEN 0 ELSE 1 END) ASC, effective_from DESC
		LIMIT 1`

	err := t.db.QueryRowContext(ctx, query, orgID, country, region, asOf, asOf, region).Scan(
		&rule.ID, &rule.OrgID, &rule.JurisdictionCode, &rule.Name, &rule.TaxType,
		&rule.CountryCode, &rule.RegionCode, &rule.RateBasisPoints, &rule.ReverseChargeB2B,
		&rule.EffectiveFrom, &rule.EffectiveTo, &rule.IsActive, &rule.CreatedAt)

	if err == sql.ErrNoRows {
		// No jurisdiction rule matched -> fallback to 0% exempt/default note
		return &TaxCalculationResult{
			JurisdictionCode: country,
			JurisdictionName: "No Matching Tax Rule",
			TaxType:          "none",
			RateBasisPoints:  0,
			RatePercent:      0,
			SubtotalCents:    req.SubtotalCents,
			TaxCents:         0,
			TotalCents:       req.SubtotalCents,
			Note:             fmt.Sprintf("No active tax rule found for %s-%s on %s", country, region, asOf),
		}, nil
	}
	if err != nil {
		return nil, err
	}

	// Handle EU VAT B2B Reverse Charge (cross-border EU transaction with valid VAT ID)
	reverseCharge := false
	effectiveRateBP := rule.RateBasisPoints
	note := fmt.Sprintf("Applied %s (effective %s)", rule.Name, rule.EffectiveFrom)

	if rule.TaxType == "vat" && rule.ReverseChargeB2B && req.IsB2B && strings.TrimSpace(req.CustomerVATID) != "" {
		isCrossBorderEU := euCountries[country] && sellerCountry != "" && sellerCountry != country
		if isCrossBorderEU || (sellerCountry == "" && euCountries[country]) {
			reverseCharge = true
			effectiveRateBP = 0
			note = fmt.Sprintf("EU VAT Reverse Charge applied for B2B VAT ID %s (Art. 196 Directive 2006/112/EC)", strings.TrimSpace(req.CustomerVATID))
		}
	}

	taxCents := CalculateTax(req.SubtotalCents, effectiveRateBP)
	return &TaxCalculationResult{
		RuleID:             rule.ID,
		JurisdictionCode:   rule.JurisdictionCode,
		JurisdictionName:   rule.Name,
		TaxType:            rule.TaxType,
		RateBasisPoints:    effectiveRateBP,
		RatePercent:        float64(effectiveRateBP) / 100.0,
		SubtotalCents:      req.SubtotalCents,
		TaxCents:           taxCents,
		TotalCents:         req.SubtotalCents + taxCents,
		ReverseChargeApply: reverseCharge,
		Note:               note,
	}, nil
}
