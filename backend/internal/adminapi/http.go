package adminapi

import (
	"bytes"
	"context"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fropti-org/admin/docs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type API struct {
	db         *pgxpool.Pool
	secretBox  cipher.AEAD
	log        *slog.Logger
	now        func() time.Time
	trustProxy bool
}

type problem struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func (p *problem) Error() string { return p.Code }

func fail(status int, code, message string) *problem {
	return &problem{Status: status, Code: code, Message: message}
}

var (
	invalid      = fail(400, "invalid_request", "Проверьте параметры запроса.")
	notFound     = fail(404, "not_found", "Объект не найден.")
	unauthorized = fail(401, "unauthorized", "Требуется вход.")
)

type endpoint func(http.ResponseWriter, *http.Request) error

func New(db *pgxpool.Pool, box cipher.AEAD, logger *slog.Logger, trustProxy bool) http.Handler {
	a := &API{db: db, secretBox: box, log: logger, trustProxy: trustProxy, now: func() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }}
	return a.routes()
}

func (a *API) routes() http.Handler {
	mux := http.NewServeMux()
	register := func(method, path string, protected bool, fn endpoint) {
		mux.HandleFunc(method+" /api/v1"+path, func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			r = r.WithContext(ctx)
			w.Header().Set("Cache-Control", "no-store")
			if r.Method != method {
				w.Header().Set("Allow", method)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if protected {
				session, err := a.readSession(r)
				if err != nil {
					// Only the session probe exposes the recovery state in OpenAPI.
					if p, ok := err.(*problem); ok && p.Status == http.StatusForbidden && path != "/auth/session" {
						err = unauthorized
					}
					a.writeError(w, r, err)
					return
				}
				if path == "/auth/session" {
					writeJSON(w, 200, session)
					return
				}
			}
			if err := fn(w, r); err != nil {
				a.writeError(w, r, err)
			}
		})
	}
	register("GET", "/openapi.yaml", true, func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = io.WriteString(w, docs.OpenAPI)
		return nil
	})
	register("GET", "/auth/registration/status", false, a.registrationStatus)
	register("POST", "/auth/registration/account", false, a.createAccount)
	register("POST", "/auth/registration/totp", false, a.confirmRegistration)
	register("POST", "/auth/login", false, a.login)
	register("POST", "/auth/login/totp", false, a.loginTotp)
	register("GET", "/auth/session", true, nil)
	register("DELETE", "/auth/session", false, a.logout)
	register("GET", "/users", true, a.listUsers)
	register("GET", "/users/{owner_id}", true, a.getUser)
	register("GET", "/users/{owner_id}/invoices", true, a.listInvoices)
	register("PUT", "/users/{owner_id}/invoices", true, a.replaceInvoices)
	register("POST", "/users/{owner_id}/confirm-payment", true, a.confirmPayment)
	register("POST", "/users/{owner_id}/revoke-premium", true, a.revokePremium)
	register("POST", "/users/{owner_id}/payment-not-received", true, a.paymentNotReceived)
	register("GET", "/users/{owner_id}/status-history", true, a.listHistory)
	register("GET", "/users/{owner_id}/tickets", true, a.listUserTickets)
	register("GET", "/tickets", true, a.listTickets)
	register("GET", "/tickets/{ticket_id}", true, a.getTicket)
	register("POST", "/tickets/{ticket_id}/take", true, a.takeTicket)
	register("POST", "/tickets/{ticket_id}/messages", true, a.addMessage)
	register("POST", "/tickets/{ticket_id}/close", true, a.closeTicket)
	return mux
}

func (a *API) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var p *problem
	if !errors.As(err, &p) {
		// Database errors can include request values; log only their class.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			a.log.Error("admin database error", "method", r.Method, "route", r.Pattern, "sqlstate", pgErr.Code)
		} else {
			a.log.Error("admin request failed", "method", r.Method, "route", r.Pattern, "type", fmt.Sprintf("%T", err))
		}
		p = fail(500, "internal_error", "Внутренняя ошибка сервера.")
	}
	if retry, ok := p.Details["retry_after_seconds"].(int); ok {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
	}
	writeJSON(w, p.Status, map[string]any{"error": p})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// All request bodies in the contract are flat objects with string values.
// Decode token by token to reject duplicate, unknown, null and case-mismatched keys.
func fields(w http.ResponseWriter, r *http.Request, required, optional []string) (map[string]string, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil || !utf8.Valid(body) {
		return nil, invalid
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, invalid
	}
	allowed := map[string]bool{}
	for _, k := range required {
		allowed[k] = true
	}
	for _, k := range optional {
		allowed[k] = true
	}
	values := map[string]string{}
	for d.More() {
		tok, err := d.Token()
		key, ok := tok.(string)
		if err != nil || !ok || !allowed[key] {
			return nil, invalid
		}
		if _, exists := values[key]; exists {
			return nil, invalid
		}
		var value *string
		if d.Decode(&value) != nil || value == nil {
			return nil, invalid
		}
		values[key] = *value
	}
	if _, err := d.Token(); err != nil {
		return nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid
	}
	for _, k := range required {
		if _, ok := values[k]; !ok {
			return nil, invalid
		}
	}
	return values, nil
}

func entityID(s string) bool {
	return s != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0) && utf8.RuneCountInString(s) <= 128
}

var ticketNumber = regexp.MustCompile(`^[0-9]{1,12}$`)

type cursor struct {
	Scope    string    `json:"s"`
	When     time.Time `json:"t"`
	Key      string    `json:"k"`
	Priority bool      `json:"p,omitempty"`
}

func parsePage(r *http.Request, scope string, filters ...string) (url.Values, int, *cursor, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, 0, nil, invalid
	}
	for _, key := range append([]string{"limit", "cursor"}, filters...) {
		if len(q[key]) > 1 {
			return nil, 0, nil, invalid
		}
	}
	limit := 25
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > 100 {
			return nil, 0, nil, invalid
		}
	}
	if !q.Has("cursor") {
		return q, limit, nil, nil
	}
	encoded := q.Get("cursor")
	if len(encoded) > 4096 {
		return nil, 0, nil, invalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	var c cursor
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Scope != scope || c.When.IsZero() || !entityID(c.Key) {
		return nil, 0, nil, invalid
	}
	return q, limit, &c, nil
}

type page[T any] struct {
	Items []T     `json:"items"`
	Next  *string `json:"next_cursor"`
}

func makePage[T any](items []T, limit int, scope string, position func(T) cursor) page[T] {
	p := page[T]{Items: items}
	if p.Items == nil {
		p.Items = []T{}
	}
	if len(items) > limit {
		p.Items = items[:limit]
		c := position(items[limit-1])
		c.Scope = scope
		data, _ := json.Marshal(c)
		encoded := base64.RawURLEncoding.EncodeToString(data)
		p.Next = &encoded
	}
	return p
}

type dbQuery interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (a *API) transaction(ctx context.Context, options pgx.TxOptions, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, a.db, options, fn)
}

func scanTime(ts *time.Time) {
	if ts != nil {
		*ts = ts.UTC()
	}
}

func missing(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound
	}
	return err
}
