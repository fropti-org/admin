package adminapi

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

type invoice struct {
	ID      string     `json:"id"`
	Owner   string     `json:"owner_id"`
	Plan    string     `json:"plan"`
	Ref     string     `json:"yk_ref"`
	URL     string     `json:"url"`
	Status  string     `json:"status"`
	Clicked *time.Time `json:"clicked_at"`
	Created time.Time  `json:"created_at"`
	Updated time.Time  `json:"updated_at"`
}

var invoiceURL = regexp.MustCompile(`^https://yookassa\.ru/my/i/([A-Za-z0-9]+)/l$`)
var plans = []string{"calendar_month", "three_months", "year"}

const invoiceColumns = `id, owner_id, plan, yk_ref, url, status, clicked_at, created_at, updated_at`

func scanInvoice(row scanner) (invoice, error) {
	var i invoice
	err := row.Scan(&i.ID, &i.Owner, &i.Plan, &i.Ref, &i.URL, &i.Status, &i.Clicked, &i.Created, &i.Updated)
	scanTime(i.Clicked)
	scanTime(&i.Created)
	scanTime(&i.Updated)
	return i, err
}

func fetchInvoices(ctx context.Context, db dbQuery, owners []string, openOnly bool) ([]invoice, error) {
	rows, err := db.Query(ctx, `SELECT `+invoiceColumns+` FROM invoices WHERE owner_id = ANY($1) AND (NOT $2 OR status = 'open')
		ORDER BY created_at DESC, id DESC`, owners, openOnly)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (invoice, error) { return scanInvoice(row) })
}

func (a *API) listInvoices(w http.ResponseWriter, r *http.Request) error {
	owner, ctx := r.PathValue("owner_id"), r.Context()
	if !entityID(owner) {
		return invalid
	}
	if err := requireOwner(ctx, a.db, owner); err != nil {
		return err
	}
	items, err := fetchInvoices(ctx, a.db, []string{owner}, false)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"items": items})
	return nil
}

func lockPremium(ctx context.Context, tx pgx.Tx, owner string) (premiumStatus, error) {
	p := premiumStatus{Owner: owner}
	err := tx.QueryRow(ctx, `SELECT status, premium_from, premium_until, updated_at
		FROM user_subscription_statuses WHERE owner_id = $1 FOR UPDATE`, owner).Scan(&p.Status, &p.From, &p.Until, &p.Updated)
	scanTime(p.From)
	scanTime(p.Until)
	scanTime(&p.Updated)
	return p, missing(err)
}

func updatePremium(ctx context.Context, tx pgx.Tx, owner, status, note string, now time.Time, until *time.Time, invoiceID *string) (premiumStatus, error) {
	p := premiumStatus{Owner: owner, Status: status, Until: until, Updated: now}
	if until != nil {
		p.From = &now
	}
	if _, err := tx.Exec(ctx, `UPDATE user_subscription_statuses SET status = $2, premium_from = $3, premium_until = $4, updated_at = $5
		WHERE owner_id = $1`, owner, status, p.From, p.Until, now); err != nil {
		return p, err
	}
	_, err := tx.Exec(ctx, `INSERT INTO user_subscription_status_history (owner_id, status, note, invoice_id, actor, created_at)
		VALUES ($1, $2, $3, $4, 'admin', $5)`, owner, status, note, invoiceID, now)
	return p, err
}

func calendarUntil(now time.Time, plan string) time.Time {
	months := 1
	switch plan {
	case "three_months":
		months = 3
	case "year":
		months = 12
	}
	year, month, day := now.Date()
	endOfMonth := time.Date(year, month+time.Month(months)+1, 0, 0, 0, 0, 0, now.Location())
	return time.Date(endOfMonth.Year(), endOfMonth.Month(), min(day, endOfMonth.Day()), now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
}

func (a *API) replaceInvoices(w http.ResponseWriter, r *http.Request) error {
	owner, ctx := r.PathValue("owner_id"), r.Context()
	if !entityID(owner) {
		return invalid
	}
	f, err := fields(w, r, plans, nil)
	if err != nil {
		return err
	}
	refs := make(map[string]string, len(plans))
	for _, plan := range plans {
		m := invoiceURL.FindStringSubmatch(f[plan])
		if m == nil {
			return fail(422, "invoice_url_invalid", "Тариф «"+plan+"»: ожидается ссылка ЮКассы; ID должен содержать только латинские буквы и цифры.")
		}
		refs[plan] = m[1]
	}
	var items []invoice
	var p premiumStatus
	err = a.transaction(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var err error
		p, err = lockPremium(ctx, tx, owner)
		if err != nil {
			return err
		}
		now := a.now()
		p = effectivePremium(p, now)
		if p.Status == "premium_active" {
			return fail(409, "premium_not_active", "Сначала отмените действующий премиум.")
		}
		if p.Status == "expired" {
			if err := recordExpiry(ctx, tx, now, owner); err != nil {
				return err
			}
		}
		for _, plan := range plans {
			if _, err := tx.Exec(ctx, `UPDATE invoices SET status = 'superseded', updated_at = $4
				WHERE owner_id = $1 AND plan = $2 AND yk_ref <> $3 AND status = 'open'`, owner, plan, refs[plan], now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO invoices (owner_id, plan, yk_ref, url, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $5) ON CONFLICT (owner_id, plan, yk_ref) DO UPDATE
				SET status = 'open', updated_at = EXCLUDED.updated_at, clicked_at = NULL WHERE invoices.status <> 'open'`,
				owner, plan, refs[plan], f[plan], now); err != nil {
				return err
			}
		}
		// Preserve payment checking on an exact retry (or while an unchanged open
		// invoice is still presented). Replacing the last presented link ends the check.
		keepChecking := false
		if p.Status == "checking_payment" {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM invoices WHERE owner_id = $1 AND status = 'open' AND clicked_at IS NOT NULL)`, owner).Scan(&keepChecking); err != nil {
				return err
			}
		}
		if p.Status != "invoices_sent" && !keepChecking {
			p, err = updatePremium(ctx, tx, owner, "invoices_sent", "Счета выставлены.", now, nil, nil)
			if err != nil {
				return err
			}
		}
		items, err = fetchInvoices(ctx, tx, []string{owner}, true)
		return err
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"invoices": items, "premium_status": p})
	return nil
}

func (a *API) confirmPayment(w http.ResponseWriter, r *http.Request) error {
	owner, ctx := r.PathValue("owner_id"), r.Context()
	f, err := fields(w, r, []string{"invoice_id"}, nil)
	id := f["invoice_id"]
	if err != nil || !entityID(owner) || !entityID(id) {
		return invalid
	}
	var p premiumStatus
	err = a.transaction(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := lockPremium(ctx, tx, owner); err != nil {
			return err
		}
		i, err := scanInvoice(tx.QueryRow(ctx, `SELECT `+invoiceColumns+` FROM invoices WHERE owner_id = $1 AND id = $2 FOR UPDATE`, owner, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fail(409, "invoice_not_found", "Счёт пользователя не найден.")
		}
		if err != nil {
			return err
		}
		if i.Status != "open" {
			p := fail(409, "invoice_not_open", "Счёт уже оплачен или перевыставлен.")
			p.Details = map[string]any{"invoice_status": i.Status}
			return p
		}
		if i.Clicked == nil {
			return fail(409, "invoice_not_presented", "Пользователь ещё не открывал этот счёт.")
		}
		now := a.now()
		if err := recordExpiry(ctx, tx, now, owner); err != nil {
			return err
		}
		until := calendarUntil(now, i.Plan)
		if _, err := tx.Exec(ctx, `UPDATE invoices SET status = CASE WHEN id = $2 THEN 'paid' ELSE 'superseded' END,
			updated_at = $3 WHERE owner_id = $1 AND (id = $2 OR status <> 'superseded')`, owner, id, now); err != nil {
			return err
		}
		p, err = updatePremium(ctx, tx, owner, "premium_active", "Оплата подтверждена.", now, &until, &id)
		return err
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, struct {
		premiumStatus
		Invoice string `json:"invoice_id"`
	}{p, id})
	return nil
}

func (a *API) revokePremium(w http.ResponseWriter, r *http.Request) error {
	return a.resetPayment(w, r, true)
}

func (a *API) paymentNotReceived(w http.ResponseWriter, r *http.Request) error {
	return a.resetPayment(w, r, false)
}

func (a *API) resetPayment(w http.ResponseWriter, r *http.Request, revoke bool) error {
	owner, ctx := r.PathValue("owner_id"), r.Context()
	if !entityID(owner) {
		return invalid
	}
	var result premiumStatus
	err := a.transaction(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		p, err := lockPremium(ctx, tx, owner)
		if err != nil {
			return err
		}
		now := a.now()
		p = effectivePremium(p, now)
		note := "Оплата не поступила."
		if revoke {
			if p.Status != "premium_active" {
				return fail(409, "premium_not_active", "У пользователя нет активного премиума.")
			}
			note = "Премиум отозван."
		} else {
			if p.Status != "checking_payment" {
				return fail(409, "no_presented_invoices", "Нет счетов, предъявленных к оплате.")
			}
			updated, err := tx.Exec(ctx, `UPDATE invoices SET clicked_at = NULL, updated_at = $2
				WHERE owner_id = $1 AND status = 'open' AND clicked_at IS NOT NULL`, owner, now)
			if err != nil {
				return err
			}
			if updated.RowsAffected() == 0 {
				return fail(409, "no_presented_invoices", "Нет счетов, предъявленных к оплате.")
			}
		}
		result, err = updatePremium(ctx, tx, owner, "invoices_sent", note, now, nil, nil)
		return err
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, result)
	return nil
}
