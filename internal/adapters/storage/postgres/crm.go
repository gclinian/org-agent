package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/adapters/storage/sanitize"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// CRM is the mock ports.CRMGateway backed by the mock_quotes table.
type CRM struct {
	pool *pgxpool.Pool
}

var _ ports.CRMGateway = (*CRM)(nil)

// NewCRM returns the mock CRM on pool.
func NewCRM(pool *pgxpool.Pool) *CRM {
	return &CRM{pool: pool}
}

// SearchQuotes implements ports.CRMGateway. The customer filter, cleaned by
// domain.CleanText first, is a case-insensitive substring match (no
// wildcards); an empty Customer
// matches every quotation. A Limit of zero or less means no limit. Ties on
// QuoteDate are broken by ascending ID.
func (c *CRM) SearchQuotes(ctx context.Context, q domain.QuoteQuery) ([]domain.Quote, error) {
	var limit any
	if q.Limit > 0 {
		limit = q.Limit
	}
	rows, err := c.pool.Query(ctx, `
		SELECT id, quote_no, customer_name, contact_name, sales_owner_id, sales_owner, quote_date, valid_until,
		       status, currency, subtotal, tax, total, payment_terms, delivery_terms, items, notes
		FROM mock_quotes
		WHERE ($1 = '' OR strpos(lower(customer_name), lower($1)) > 0)
		  AND ($2::timestamptz IS NULL OR quote_date >= $2)
		  AND ($3::timestamptz IS NULL OR quote_date <= $3)
		ORDER BY quote_date DESC, id COLLATE "C"
		LIMIT $4`, sanitize.Text(q.Customer), nullTime(q.From), nullTime(q.To), limit)
	if err != nil {
		return nil, fmt.Errorf("postgres: search quotes: %w", err)
	}
	quotes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Quote, error) {
		var (
			qt     domain.Quote
			status string
			items  []byte
		)
		err := row.Scan(&qt.ID, &qt.QuoteNo, &qt.CustomerName, &qt.ContactName, &qt.SalesOwnerID, &qt.SalesOwner,
			&qt.QuoteDate, &qt.ValidUntil, &status, &qt.Currency, &qt.Subtotal, &qt.Tax, &qt.Total,
			&qt.PaymentTerms, &qt.DeliveryTerms, &items, &qt.Notes)
		if err != nil {
			return qt, err
		}
		qt.Status = domain.QuoteStatus(status)
		qt.QuoteDate, qt.ValidUntil = utc(qt.QuoteDate), utc(qt.ValidUntil)
		qt.Items = []domain.QuoteItem{}
		if err := json.Unmarshal(items, &qt.Items); err != nil {
			return qt, fmt.Errorf("decode items of quote %s: %w", qt.ID, err)
		}
		return qt, nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: search quotes: %w", err)
	}
	return quotes, nil
}

// AddQuotes inserts quotations, replacing those with the same ID. It is
// meant for seeding and tests; nil Items are stored as an empty list.
func (c *CRM) AddQuotes(ctx context.Context, quotes ...domain.Quote) error {
	batch := &pgx.Batch{}
	for _, q := range quotes {
		items, err := marshalList(q.Items)
		if err != nil {
			return fmt.Errorf("postgres: add quote %s: encode items: %w", q.ID, err)
		}
		batch.Queue(`
			INSERT INTO mock_quotes (id, quote_no, customer_name, contact_name, sales_owner_id, sales_owner,
				quote_date, valid_until, status, currency, subtotal, tax, total, payment_terms, delivery_terms, items, notes)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
			ON CONFLICT (id) DO UPDATE SET
				quote_no = EXCLUDED.quote_no, customer_name = EXCLUDED.customer_name,
				contact_name = EXCLUDED.contact_name, sales_owner_id = EXCLUDED.sales_owner_id,
				sales_owner = EXCLUDED.sales_owner, quote_date = EXCLUDED.quote_date,
				valid_until = EXCLUDED.valid_until, status = EXCLUDED.status, currency = EXCLUDED.currency,
				subtotal = EXCLUDED.subtotal, tax = EXCLUDED.tax, total = EXCLUDED.total,
				payment_terms = EXCLUDED.payment_terms, delivery_terms = EXCLUDED.delivery_terms,
				items = EXCLUDED.items, notes = EXCLUDED.notes`,
			q.ID, q.QuoteNo, q.CustomerName, q.ContactName, q.SalesOwnerID, q.SalesOwner,
			q.QuoteDate, q.ValidUntil, string(q.Status), q.Currency, q.Subtotal, q.Tax, q.Total,
			q.PaymentTerms, q.DeliveryTerms, items, q.Notes)
	}
	if err := c.pool.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("postgres: add quotes: %w", err)
	}
	return nil
}
