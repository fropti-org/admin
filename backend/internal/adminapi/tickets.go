package adminapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

type ticket struct {
	ID       string     `json:"id"`
	Owner    string     `json:"owner_id"`
	Username *string    `json:"username"`
	Subject  string     `json:"subject"`
	Status   string     `json:"status"`
	Created  time.Time  `json:"created_at"`
	Taken    *time.Time `json:"taken_at"`
	Closed   *time.Time `json:"closed_at"`
	Updated  time.Time  `json:"updated_at"`
	rowID    int64
}

type ticketMessage struct {
	ID      int64     `json:"id"`
	Ticket  string    `json:"ticket_id"`
	Kind    string    `json:"kind"`
	Body    string    `json:"body"`
	Created time.Time `json:"created_at"`
}

type ticketDetail struct {
	ticket
	Messages []ticketMessage `json:"messages"`
}

const ticketProjection = `SELECT t.id, t.number, t.owner_id, p.login, t.subject, t.status, t.created_at, t.taken_at, t.closed_at, t.updated_at
	FROM tickets t LEFT JOIN password_accounts p USING (owner_id)`

func scanTicket(row scanner) (ticket, error) {
	var t ticket
	var number int64
	err := row.Scan(&t.rowID, &number, &t.Owner, &t.Username, &t.Subject, &t.Status, &t.Created, &t.Taken, &t.Closed, &t.Updated)
	t.ID = strconv.FormatInt(number, 10)
	scanTime(&t.Created)
	scanTime(t.Taken)
	scanTime(t.Closed)
	scanTime(&t.Updated)
	return t, err
}

func fetchTickets(ctx context.Context, db dbQuery, owner, status string, when *time.Time, number int64, limit *int) ([]ticket, error) {
	rows, err := db.Query(ctx, ticketProjection+` WHERE ($1 = '' OR t.owner_id = $1) AND ($2 = '' OR t.status = $2)
		AND ($3::timestamptz IS NULL OR (t.updated_at, t.number) < ($3, $4))
		ORDER BY t.updated_at DESC, t.number DESC LIMIT $5`, owner, status, when, number, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ticket, error) { return scanTicket(row) })
}

func fetchThread(ctx context.Context, db dbQuery, t ticket) (ticketDetail, error) {
	d := ticketDetail{ticket: t}
	rows, err := db.Query(ctx, `SELECT id, kind, body, created_at FROM ticket_messages WHERE ticket_id = $1 ORDER BY created_at, id`, t.rowID)
	if err != nil {
		return d, err
	}
	d.Messages, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ticketMessage, error) {
		m := ticketMessage{Ticket: t.ID}
		err := row.Scan(&m.ID, &m.Kind, &m.Body, &m.Created)
		scanTime(&m.Created)
		return m, err
	})
	return d, err
}

type ticketCounts struct {
	All        int64 `json:"all"`
	New        int64 `json:"new"`
	InProgress int64 `json:"in_progress"`
	Waiting    int64 `json:"waiting_for_user"`
	Closed     int64 `json:"closed"`
}

func (a *API) listTickets(w http.ResponseWriter, r *http.Request) error {
	return a.ticketPage(w, r, "")
}

func (a *API) listUserTickets(w http.ResponseWriter, r *http.Request) error {
	owner := r.PathValue("owner_id")
	if !entityID(owner) {
		return invalid
	}
	return a.ticketPage(w, r, owner)
}

func (a *API) ticketPage(w http.ResponseWriter, r *http.Request, owner string) error {
	scope := "tickets"
	var filters []string
	if owner != "" {
		scope += ":" + owner
	} else {
		filters = []string{"status"}
	}
	q, limit, cur, err := parsePage(r, scope, filters...)
	if err != nil {
		return err
	}
	status := ""
	if owner == "" && q.Has("status") {
		status = q.Get("status")
		switch status {
		case "new", "in_progress", "waiting_for_user", "closed":
		default:
			return invalid
		}
	}
	var when *time.Time
	var number int64
	if cur != nil {
		if !ticketNumber.MatchString(cur.Key) {
			return invalid
		}
		when = &cur.When
		number, _ = strconv.ParseInt(cur.Key, 10, 64)
	}
	ctx := r.Context()
	var items []ticket
	var counts ticketCounts
	err = a.transaction(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if owner != "" {
			if err := requireOwner(ctx, tx, owner); err != nil {
				return err
			}
		} else {
			if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status = 'new'), count(*) FILTER (WHERE status = 'in_progress'),
				count(*) FILTER (WHERE status = 'waiting_for_user'), count(*) FILTER (WHERE status = 'closed') FROM tickets`).
				Scan(&counts.All, &counts.New, &counts.InProgress, &counts.Waiting, &counts.Closed); err != nil {
				return err
			}
		}
		var err error
		fetch := limit + 1
		items, err = fetchTickets(ctx, tx, owner, status, when, number, &fetch)
		return err
	})
	if err != nil {
		return err
	}
	p := makePage(items, limit, scope, func(t ticket) cursor { return cursor{When: t.Updated, Key: t.ID} })
	if owner != "" {
		writeJSON(w, 200, p)
	} else {
		writeJSON(w, 200, struct {
			page[ticket]
			Counts ticketCounts `json:"counts"`
		}{p, counts})
	}
	return nil
}

func ticketPath(r *http.Request) (int64, error) {
	value := r.PathValue("ticket_id")
	if !ticketNumber.MatchString(value) {
		return 0, invalid
	}
	number, _ := strconv.ParseInt(value, 10, 64)
	return number, nil
}

func (a *API) getTicket(w http.ResponseWriter, r *http.Request) error {
	number, err := ticketPath(r)
	if err != nil {
		return err
	}
	ctx, now := r.Context(), a.now()
	var d ticketDetail
	var u userCore
	err = a.transaction(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		t, err := scanTicket(tx.QueryRow(ctx, ticketProjection+` WHERE t.number = $1`, number))
		if err != nil {
			return missing(err)
		}
		d, err = fetchThread(ctx, tx, t)
		if err != nil {
			return err
		}
		u, err = getUserCore(ctx, tx, t.Owner, now)
		if err != nil {
			return err
		}
		return recordExpiry(ctx, tx, now, t.Owner)
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, struct {
		ticketDetail
		User userCore `json:"user"`
	}{d, u})
	return nil
}

func (a *API) takeTicket(w http.ResponseWriter, r *http.Request) error {
	return a.changeTicket(w, r, "take", "", "")
}

func (a *API) closeTicket(w http.ResponseWriter, r *http.Request) error {
	return a.changeTicket(w, r, "close", "", "")
}

func (a *API) addMessage(w http.ResponseWriter, r *http.Request) error {
	f, err := fields(w, r, []string{"body"}, []string{"kind"})
	body, kind := f["body"], f["kind"]
	if err != nil || body == "" || utf8.RuneCountInString(body) > 10000 || strings.ContainsRune(body, 0) {
		return invalid
	}
	if _, ok := f["kind"]; !ok {
		kind = "admin_reply"
	}
	if kind != "admin_reply" && kind != "internal_note" {
		return invalid
	}
	return a.changeTicket(w, r, "message", kind, body)
}

func (a *API) changeTicket(w http.ResponseWriter, r *http.Request, action, kind, body string) error {
	number, err := ticketPath(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var d ticketDetail
	err = a.transaction(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		t, err := scanTicket(tx.QueryRow(ctx, ticketProjection+` WHERE t.number = $1 FOR UPDATE OF t`, number))
		if err != nil {
			return missing(err)
		}
		now := a.now()
		message := func(kind, body string) error {
			_, err := tx.Exec(ctx, `INSERT INTO ticket_messages (ticket_id, kind, body, created_at) VALUES ($1, $2, $3, $4)`, t.rowID, kind, body, now)
			return err
		}
		changed := true
		switch action {
		case "take":
			switch t.Status {
			case "new":
				t.Status, t.Taken = "in_progress", &now
				err = message("system", "Обращение взято в работу.")
			case "in_progress":
				changed = false
			default:
				return fail(409, "ticket_not_takeable", "Обращение нельзя взять в работу в текущем статусе.")
			}
		case "close":
			if t.Status == "closed" {
				changed = false
			} else {
				t.Status, t.Closed = "closed", &now
				err = message("system", "Обращение закрыто.")
			}
		case "message":
			if kind == "admin_reply" {
				switch t.Status {
				case "closed":
					t.Status, t.Closed = "in_progress", nil
					err = message("system", "Обращение открыто повторно.")
				case "new":
					t.Taken = &now
					err = message("system", "Обращение взято в работу.")
					fallthrough
				default:
					t.Status = "waiting_for_user"
				}
			}
			if err == nil {
				err = message(kind, body)
			}
		}
		if err != nil {
			return err
		}
		if changed {
			t.Updated = now
			if _, err := tx.Exec(ctx, `UPDATE tickets SET status = $2, taken_at = $3, closed_at = $4, updated_at = $5 WHERE id = $1`,
				t.rowID, t.Status, t.Taken, t.Closed, t.Updated); err != nil {
				return err
			}
		}
		d, err = fetchThread(ctx, tx, t)
		return err
	})
	if err != nil {
		return err
	}
	status := http.StatusOK
	if action == "message" {
		status = http.StatusCreated
	}
	writeJSON(w, status, d)
	return nil
}
