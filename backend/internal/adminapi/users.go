package adminapi

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type premiumStatus struct {
	Owner   string     `json:"owner_id"`
	Status  string     `json:"status"`
	From    *time.Time `json:"premium_from"`
	Until   *time.Time `json:"premium_until"`
	Updated time.Time  `json:"updated_at"`
}

type userCore struct {
	Owner    string        `json:"owner_id"`
	Username *string       `json:"username"`
	Account  *int64        `json:"account_number"`
	Premium  premiumStatus `json:"premium_status"`
	Seen     *time.Time    `json:"last_seen_at"`
}

type userRow struct {
	userCore
	Invoices []invoice `json:"open_invoices"`
}

type userDetail struct {
	userCore
	Invoices []invoice     `json:"invoices"`
	History  []statusEvent `json:"status_history"`
	Tickets  []ticket      `json:"tickets"`
}

type statusEvent struct {
	ID      int64     `json:"id"`
	Status  string    `json:"status"`
	Note    *string   `json:"note"`
	Invoice *string   `json:"invoice_id"`
	Actor   string    `json:"actor"`
	Created time.Time `json:"created_at"`
}

func effectivePremium(p premiumStatus, now time.Time) premiumStatus {
	if p.Status == "premium_active" && p.Until != nil && !p.Until.After(now) {
		p.Status, p.Updated = "expired", *p.Until
		p.From, p.Until = nil, nil
	}
	return p
}

func requiresAction(status string) bool {
	return status == "awaiting_invoices" || status == "checking_payment" || status == "expired"
}

func recordExpiry(ctx context.Context, db dbQuery, now time.Time, owner string) error {
	_, err := db.Exec(ctx, `INSERT INTO user_subscription_status_history (owner_id, status, note, actor, created_at)
		SELECT owner_id, 'expired', 'Срок премиума истёк.', 'system', premium_until FROM user_subscription_statuses
		WHERE status = 'premium_active' AND premium_until <= $1 AND ($2 = '' OR owner_id = $2)
		ORDER BY owner_id
		ON CONFLICT (owner_id, created_at) WHERE status = 'expired' AND actor = 'system' DO NOTHING`, now, owner)
	return err
}

const userProjection = `
	SELECT u.owner_id, p.login, u.account_number, u.last_seen_at, s.status, s.premium_from, s.premium_until, s.updated_at,
		(s.status = 'premium_active' AND s.premium_until <= $1) AS ended
	FROM users u JOIN user_subscription_statuses s USING (owner_id) LEFT JOIN password_accounts p USING (owner_id)`

type scanner interface{ Scan(...any) error }

func scanUser(row scanner, now time.Time) (userCore, error) {
	var u userCore
	var ended bool
	err := row.Scan(&u.Owner, &u.Username, &u.Account, &u.Seen, &u.Premium.Status, &u.Premium.From, &u.Premium.Until, &u.Premium.Updated, &ended)
	u.Premium.Owner = u.Owner
	scanTime(u.Seen)
	scanTime(u.Premium.From)
	scanTime(u.Premium.Until)
	scanTime(&u.Premium.Updated)
	u.Premium = effectivePremium(u.Premium, now)
	return u, err
}

func getUserCore(ctx context.Context, db dbQuery, owner string, now time.Time) (userCore, error) {
	u, err := scanUser(db.QueryRow(ctx, userProjection+` WHERE u.owner_id = $2`, now, owner), now)
	return u, missing(err)
}

func requireOwner(ctx context.Context, db dbQuery, owner string) error {
	var found bool
	err := db.QueryRow(ctx, `SELECT true FROM users WHERE owner_id = $1`, owner).Scan(&found)
	return missing(err)
}

type userCounts struct {
	Action int64 `json:"action_required"`
	Total  int64 `json:"total"`
}

func (a *API) listUsers(w http.ResponseWriter, r *http.Request) error {
	q, limit, cur, err := parsePage(r, "users", "action_required")
	if err != nil {
		return err
	}
	action := q.Get("action_required")
	if q.Has("action_required") && action != "true" && action != "false" {
		return invalid
	}
	var when *time.Time
	var key string
	var priority bool
	if cur != nil {
		when, key, priority = &cur.When, cur.Key, cur.Priority
	}
	now, ctx := a.now(), r.Context()
	var counts userCounts
	var users []userRow
	err = a.transaction(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := recordExpiry(ctx, tx, now, ""); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status IN ('awaiting_invoices', 'checking_payment', 'expired')
			OR (status = 'premium_active' AND premium_until <= $1)), count(*) FROM user_subscription_statuses`, now).Scan(&counts.Action, &counts.Total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `WITH projected AS (`+userProjection+`), ranked AS (
			SELECT *, (ended OR status IN ('awaiting_invoices', 'checking_payment', 'expired')) AS priority,
			CASE WHEN ended THEN premium_until ELSE updated_at END AS sort_time FROM projected
		) SELECT owner_id, login, account_number, last_seen_at, status, premium_from, premium_until, updated_at, ended
		FROM ranked WHERE (NOT $2 OR priority) AND
		($3::timestamptz IS NULL OR (priority, sort_time, owner_id) < ($4, $3, $5))
		ORDER BY priority DESC, sort_time DESC, owner_id DESC LIMIT $6`, now, action == "true", when, priority, key, limit+1)
		if err != nil {
			return err
		}
		users, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (userRow, error) {
			u, err := scanUser(row, now)
			return userRow{u, []invoice{}}, err
		})
		if err != nil {
			return err
		}
		owners := make([]string, 0, min(limit, len(users)))
		for _, u := range users[:min(limit, len(users))] {
			owners = append(owners, u.Owner)
		}
		if len(owners) == 0 {
			return nil
		}
		invoices, err := fetchInvoices(ctx, tx, owners, true)
		if err != nil {
			return err
		}
		byOwner := make(map[string][]invoice)
		for _, inv := range invoices {
			byOwner[inv.Owner] = append(byOwner[inv.Owner], inv)
		}
		for i := range users {
			if v := byOwner[users[i].Owner]; v != nil {
				users[i].Invoices = v
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, struct {
		page[userRow]
		Counts userCounts `json:"counts"`
	}{
		makePage(users, limit, "users", func(u userRow) cursor {
			return cursor{When: u.Premium.Updated, Key: u.Owner, Priority: requiresAction(u.Premium.Status)}
		}), counts,
	})
	return nil
}

func (a *API) getUser(w http.ResponseWriter, r *http.Request) error {
	owner, ctx, now := r.PathValue("owner_id"), r.Context(), a.now()
	if !entityID(owner) {
		return invalid
	}
	var detail userDetail
	err := a.transaction(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var err error
		detail.userCore, err = getUserCore(ctx, tx, owner, now)
		if err != nil {
			return err
		}
		if err := recordExpiry(ctx, tx, now, owner); err != nil {
			return err
		}
		detail.Invoices, err = fetchInvoices(ctx, tx, []string{owner}, false)
		if err != nil {
			return err
		}
		detail.History, err = fetchHistory(ctx, tx, owner, 5, nil, 0)
		if err != nil {
			return err
		}
		detail.Tickets, err = fetchTickets(ctx, tx, owner, "", nil, 0, nil)
		return err
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, detail)
	return nil
}

func fetchHistory(ctx context.Context, db dbQuery, owner string, limit int, when *time.Time, id int64) ([]statusEvent, error) {
	rows, err := db.Query(ctx, `SELECT id, status, note, invoice_id, actor, created_at FROM user_subscription_status_history
		WHERE owner_id = $1 AND ($2::timestamptz IS NULL OR (created_at, id) < ($2, $3))
		ORDER BY created_at DESC, id DESC LIMIT $4`, owner, when, id, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (statusEvent, error) {
		var ev statusEvent
		err := row.Scan(&ev.ID, &ev.Status, &ev.Note, &ev.Invoice, &ev.Actor, &ev.Created)
		scanTime(&ev.Created)
		return ev, err
	})
}

func (a *API) listHistory(w http.ResponseWriter, r *http.Request) error {
	owner, ctx := r.PathValue("owner_id"), r.Context()
	if !entityID(owner) {
		return invalid
	}
	scope := "history:" + owner
	_, limit, cur, err := parsePage(r, scope)
	if err != nil {
		return err
	}
	var when *time.Time
	var id int64
	if cur != nil {
		when = &cur.When
		id, err = strconv.ParseInt(cur.Key, 10, 64)
		if err != nil || id < 1 {
			return invalid
		}
	}
	var items []statusEvent
	err = a.transaction(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := requireOwner(ctx, tx, owner); err != nil {
			return err
		}
		if err := recordExpiry(ctx, tx, a.now(), owner); err != nil {
			return err
		}
		var err error
		items, err = fetchHistory(ctx, tx, owner, limit+1, when, id)
		return err
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, makePage(items, limit, scope, func(e statusEvent) cursor { return cursor{When: e.Created, Key: strconv.FormatInt(e.ID, 10)} }))
	return nil
}
