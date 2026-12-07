package memory

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/gclinian/org-agent/internal/adapters/storage/sanitize"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// CRM is an in-memory ports.CRMGateway backed by a list of quotations. It is
// safe for concurrent use.
type CRM struct {
	mu     sync.RWMutex
	quotes []domain.Quote
}

var _ ports.CRMGateway = (*CRM)(nil)

// NewCRM returns a CRM without quotations.
func NewCRM() *CRM {
	return &CRM{}
}

// ReplaceQuotes replaces every stored quotation with quotes. It is meant for
// seeding.
func (c *CRM) ReplaceQuotes(quotes []domain.Quote) {
	stored := make([]domain.Quote, len(quotes))
	for i, q := range quotes {
		stored[i] = cloneQuote(q)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.quotes = stored
}

// AddQuotes appends quotations to the stored ones. It is meant for seeding
// and tests.
func (c *CRM) AddQuotes(quotes ...domain.Quote) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, q := range quotes {
		c.quotes = append(c.quotes, cloneQuote(q))
	}
}

// SearchQuotes implements ports.CRMGateway. The customer filter is cleaned
// by domain.CleanText first, like the PostgreSQL CRM's; an empty Customer
// matches every quotation; a Limit of zero or less means no limit. Ties on QuoteDate are
// broken by ascending ID.
func (c *CRM) SearchQuotes(ctx context.Context, q domain.QuoteQuery) ([]domain.Quote, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	needle := strings.ToLower(sanitize.Text(q.Customer))

	c.mu.RLock()
	out := make([]domain.Quote, 0)
	for _, quote := range c.quotes {
		if needle != "" && !strings.Contains(strings.ToLower(quote.CustomerName), needle) {
			continue
		}
		if !q.From.IsZero() && quote.QuoteDate.Before(q.From) {
			continue
		}
		if !q.To.IsZero() && quote.QuoteDate.After(q.To) {
			continue
		}
		out = append(out, cloneQuote(quote))
	}
	c.mu.RUnlock()

	slices.SortFunc(out, func(a, b domain.Quote) int {
		return cmp.Or(b.QuoteDate.Compare(a.QuoteDate), cmp.Compare(a.ID, b.ID))
	})
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}
