package adminapi

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fropti-org/admin/docs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp/totp"
)

func integrationDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("FROPTI_ADMIN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set FROPTI_ADMIN_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx := context.Background()
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(root.Close)
	schema := "admin_test_" + hex.EncodeToString([]byte(fmt.Sprint(time.Now().UnixNano())))
	if _, err := root.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := root.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	dir := os.Getenv("FROPTI_MAIN_MIGRATIONS")
	if dir == "" {
		dir = filepath.Join("..", "..", "..", "..", "backend", "migrations")
	}
	paths, err := filepath.Glob(filepath.Join(dir, "0*.sql"))
	if err != nil || len(paths) < 12 {
		t.Fatalf("main backend migrations not found: %s (%v)", dir, err)
	}
	apply := func(path string) {
		t.Helper()
		sql, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, string(sql)); return err })
		if err != nil {
			t.Fatalf("migration %s: %v", path, err)
		}
	}
	for _, path := range paths[:11] {
		apply(path)
	}
	legacyAccount(t, db, "before", "Alice")
	apply(paths[11])
	legacyAccount(t, db, "after", "Bob")
	apply(paths[11])
	return db
}

func legacyAccount(t *testing.T, db *pgxpool.Pool, id, name string) {
	t.Helper()
	ctx := context.Background()
	if err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO owners (id) VALUES ($1)`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO password_accounts (owner_id,login,password_hash,question_template,answer_hash)
			VALUES ($1,$2,'test','first_pet_name','test')`, id, name)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type testClient struct {
	url    string
	client *http.Client
}

func apiCall(t *testing.T, s testClient, method, path, body string, status int, code string) map[string]any {
	t.Helper()
	r, err := http.NewRequest(method, s.url+"/api/v1"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != status {
		t.Fatalf("%s %s: got %d want %d: %s", method, path, res.StatusCode, status, raw)
	}
	if res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("missing no-store")
	}
	if path == "/openapi.yaml" && status == 200 {
		if string(raw) != docs.OpenAPI || res.Header.Get("Content-Type") != "application/yaml" {
			t.Fatal("OpenAPI mismatch")
		}
		return nil
	}
	if status == 204 {
		if len(raw) != 0 {
			t.Fatal("204 response has body")
		}
		return nil
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("bad JSON: %v %s", err, raw)
	}
	if code != "" && v["error"].(map[string]any)["code"] != code {
		t.Fatalf("%s %s: got %s, want %s", method, path, raw, code)
	}
	if status == 429 {
		retry := v["error"].(map[string]any)["details"].(map[string]any)["retry_after_seconds"]
		if res.Header.Get("Retry-After") != fmt.Sprint(retry) || retry != float64(30) {
			t.Fatalf("invalid Retry-After: %v %v", res.Header, retry)
		}
	}
	for _, c := range res.Cookies() {
		if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
			t.Fatalf("bad cookie attributes: %s", c.Name)
		}
	}
	return v
}

func TestAPIWithPostgres(t *testing.T) {
	db := integrationDB(t)
	ctx := context.Background()
	block, _ := aes.NewCipher(make([]byte, 32))
	box, _ := cipher.NewGCM(block)
	now := time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)
	clock := now
	a := &API{db: db, secretBox: box, log: slog.New(slog.NewTextHandler(os.Stderr, nil)), now: func() time.Time { return clock }}
	server := httptest.NewTLSServer(a.routes())
	t.Cleanup(server.Close)
	client := server.Client()
	client.Jar, _ = cookiejar.New(nil)
	s := testClient{server.URL, client}
	call := func(method, path, body string, status int, code string) map[string]any {
		t.Helper()
		return apiCall(t, s, method, path, body, status, code)
	}
	get := func(path string) map[string]any { t.Helper(); return call("GET", path, "", 200, "") }
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const pw = `{"password":"Valid Test 123"}`
	const wrong = `{"password":"Wrong Test 123"}`
	codeFor := func(setup map[string]any) string {
		t.Helper()
		secret := strings.ReplaceAll(setup["secret"].(string), " ", "")
		code, err := totp.GenerateCode(secret, clock)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"code":%q}`, code)
	}
	if got := get("/auth/registration/status"); got["state"] != "none" || got["login"] != nil {
		t.Fatal(got)
	}
	call("GET", "/users", "", 401, "unauthorized")
	call("GET", "/openapi.yaml", "", 401, "unauthorized")
	call("POST", "/auth/registration/totp", `{"code":"000000"}`, 409, "registration_not_pending")
	first := call("POST", "/auth/registration/account", pw, 201, "")
	second := call("POST", "/auth/registration/account", pw, 200, "")
	if img, err := png.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(second["qr_png_base64"].(string)))); err != nil || img.Width != 192 || img.Height != 192 {
		t.Fatalf("invalid setup PNG: %v (%v)", img, err)
	}
	if first["secret"] == second["secret"] || get("/auth/registration/status")["state"] != "pending_totp" {
		t.Fatal("secret not reissued")
	}
	call("POST", "/auth/registration/totp", codeFor(second), 200, "")
	if get("/auth/registration/status")["state"] != "completed" {
		t.Fatal("bootstrap not completed")
	}
	call("POST", "/auth/registration/account", pw, 409, "account_already_exists")
	get("/openapi.yaml")
	get("/auth/session")
	exec(`UPDATE moderators SET totp_confirmed = false`)
	call("GET", "/auth/session", "", 403, "admin_totp_not_confirmed")
	call("GET", "/users", "", 401, "unauthorized")
	exec(`UPDATE moderators SET totp_confirmed = true`)
	call("DELETE", "/auth/session", "", 204, "")
	call("DELETE", "/auth/session", "", 204, "")
	call("POST", "/auth/login", wrong, 401, "invalid_credentials")
	call("POST", "/auth/login", pw, 200, "")
	wrongCode := `{"code":"000000"}`
	if codeFor(second) == wrongCode {
		wrongCode = `{"code":"999999"}`
	}
	call("POST", "/auth/login/totp", wrongCode, 401, "invalid_totp")
	call("POST", "/auth/login", wrong, 429, "rate_limited")
	call("POST", "/auth/login/totp", codeFor(second), 429, "rate_limited")
	clock = clock.Add(31 * time.Second)
	call("POST", "/auth/login", wrong, 401, "invalid_credentials")
	call("POST", "/auth/login", pw, 200, "")
	u, _ := url.Parse(server.URL)
	var preauth *http.Cookie
	for _, c := range client.Jar.Cookies(u) {
		if c.Name == preauthCookie {
			preauth = c
		}
	}
	if preauth == nil {
		t.Fatal("missing preauth cookie")
	}
	call("POST", "/auth/login/totp", codeFor(second), 200, "")
	client.Jar.SetCookies(u, []*http.Cookie{preauth})
	call("POST", "/auth/login/totp", codeFor(second), 401, "preauth_required")
	var failures int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM admin_login_attempts`).Scan(&failures); err != nil || failures != 0 {
		t.Fatalf("attempts not reset: %d %v", failures, err)
	}

	exec(`UPDATE user_subscription_statuses SET updated_at = $1`, now)
	users1 := get("/users?limit=1")
	users2 := get("/users?limit=1&cursor=" + url.QueryEscape(users1["next_cursor"].(string)))
	owner := func(v map[string]any) string { return v["items"].([]any)[0].(map[string]any)["owner_id"].(string) }
	if owner(users1) == owner(users2) || users2["next_cursor"] != nil {
		t.Fatal("user pagination missed an account")
	}
	for _, test := range []struct {
		id, login string
		number    int
	}{{"before", "Alice", 1}, {"after", "Bob", 2}} {
		v := get("/users/" + test.id)
		if v["username"] != test.login || v["account_number"] != float64(test.number) || v["last_seen_at"] != nil || v["premium_status"].(map[string]any)["status"] != "awaiting_invoices" || len(v["invoices"].([]any)) != 0 {
			t.Fatal(v)
		}
	}
	call("GET", "/users/missing", "", 404, "not_found")
	call("GET", "/users?limit=0", "", 400, "invalid_request")
	path := "/users/before"
	const invoices = `{"calendar_month":"https://yookassa.ru/my/i/M/l","three_months":"https://yookassa.ru/my/i/T/l","year":"https://yookassa.ru/my/i/Y/l"}`
	call("PUT", path+"/invoices", strings.Replace(invoices, "/M/", "/M-a/", 1), 422, "invoice_url_invalid")
	opened := call("PUT", path+"/invoices", invoices, 200, "")
	call("PUT", path+"/invoices", invoices, 200, "")
	if len(get(path + "/invoices")["items"].([]any)) != 3 {
		t.Fatal("non-idempotent PUT")
	}
	var invoiceID string
	for _, raw := range opened["invoices"].([]any) {
		i := raw.(map[string]any)
		if i["plan"] == "calendar_month" {
			invoiceID = i["id"].(string)
		}
	}
	pay := fmt.Sprintf(`{"invoice_id":%q}`, invoiceID)
	call("POST", path+"/confirm-payment", `{"invoice_id":"missing"}`, 409, "invoice_not_found")
	call("POST", path+"/confirm-payment", pay, 409, "invoice_not_presented")
	call("POST", path+"/payment-not-received", "", 409, "no_presented_invoices")
	click := func() {
		exec(`UPDATE user_subscription_statuses SET status = 'checking_payment' WHERE owner_id = 'before'`)
		exec(`UPDATE invoices SET clicked_at = $2 WHERE id = $1`, invoiceID, clock)
	}
	click()
	call("POST", path+"/payment-not-received", "", 200, "")
	call("POST", path+"/confirm-payment", pay, 409, "invoice_not_presented")
	click()
	type paymentResponse struct {
		Status int
		Body   map[string]any
		Err    error
	}
	responses := make(chan paymentResponse, 2)
	var payments sync.WaitGroup
	for range 2 {
		payments.Go(func() {
			response, err := client.Post(server.URL+"/api/v1"+path+"/confirm-payment", "application/json", strings.NewReader(pay))
			if err != nil {
				responses <- paymentResponse{Err: err}
				return
			}
			defer response.Body.Close()
			var v map[string]any
			err = json.NewDecoder(response.Body).Decode(&v)
			responses <- paymentResponse{response.StatusCode, v, err}
		})
	}
	payments.Wait()
	close(responses)
	var confirmed map[string]any
	conflicts := 0
	for response := range responses {
		if response.Err != nil {
			t.Fatal(response.Err)
		}
		switch response.Status {
		case 200:
			confirmed = response.Body
		case 409:
			if response.Body["error"].(map[string]any)["code"] != "invoice_not_open" {
				t.Fatal(response.Body)
			}
			conflicts++
		default:
			t.Fatal(response)
		}
	}
	if conflicts != 1 || confirmed == nil {
		t.Fatalf("expected one activation and one conflict, got %v %d", confirmed, conflicts)
	}
	if confirmed["status"] != "premium_active" || confirmed["premium_until"] != "2026-02-28T12:00:31Z" {
		t.Fatal(confirmed)
	}
	for _, raw := range get(path + "/invoices")["items"].([]any) {
		if raw.(map[string]any)["status"] == "open" {
			t.Fatal("invoice left open")
		}
	}
	if p := call("POST", path+"/confirm-payment", pay, 409, "invoice_not_open"); p["error"].(map[string]any)["details"].(map[string]any)["invoice_status"] != "paid" {
		t.Fatal(p)
	}
	call("PUT", path+"/invoices", invoices, 409, "premium_not_active")
	call("POST", path+"/revoke-premium", "", 200, "")
	call("POST", path+"/revoke-premium", "", 409, "premium_not_active")
	call("PUT", path+"/invoices", invoices, 200, "")
	if len(get(path + "/invoices")["items"].([]any)) != 3 {
		t.Fatal("reopened links duplicated")
	}
	click()
	call("POST", path+"/confirm-payment", pay, 200, "")
	clock = clock.AddDate(0, 2, 0)
	call("GET", "/auth/session", "", 401, "unauthorized")
	call("POST", "/auth/login", pw, 200, "")
	call("POST", "/auth/login/totp", codeFor(second), 200, "")
	get("/users?action_required=true")
	if got := get(path)["premium_status"].(map[string]any); got["status"] != "expired" || got["premium_until"] != nil {
		t.Fatal(got)
	}
	history := get(path + "/status-history?limit=100")["items"].([]any)
	expired := 0
	for _, raw := range history {
		if raw.(map[string]any)["status"] == "expired" {
			expired++
		}
	}
	var stored string
	if err := db.QueryRow(ctx, `SELECT status FROM user_subscription_statuses WHERE owner_id = 'before'`).Scan(&stored); err != nil || expired != 1 || stored != "premium_active" {
		t.Fatalf("expiry: events=%d stored=%s err=%v", expired, stored, err)
	}

	if get("/tickets")["counts"].(map[string]any)["all"] != float64(0) {
		t.Fatal("nonempty initial ticket queue")
	}
	exec(`INSERT INTO tickets (owner_id,number,subject,updated_at) VALUES ('before',999,'Older number',$1), ('before',2419,'Help',$1)`, clock)
	exec(`INSERT INTO ticket_messages (ticket_id,kind,body) SELECT id,'user_message','Question' FROM tickets WHERE number=2419`)
	tickets := get("/tickets?limit=1&status=new")
	if tickets["items"].([]any)[0].(map[string]any)["id"] != "2419" {
		t.Fatal("numerical tie-breaker incorrect")
	}
	if len(get(path + "/tickets")["items"].([]any)) != 2 {
		t.Fatal("owner tickets missing")
	}
	const tp = "/tickets/2419"
	if get(tp)["user"].(map[string]any)["owner_id"] != "before" {
		t.Fatal("ticket context missing")
	}
	call("POST", tp+"/take", "", 200, "")
	taken := call("POST", tp+"/take", "", 200, "")
	if len(taken["messages"].([]any)) != 2 || taken["user"] != nil {
		t.Fatal(taken)
	}
	call("POST", tp+"/messages", `{"body":"x","kind":"system"}`, 400, "invalid_request")
	note := call("POST", tp+"/messages", `{"body":"Secret note","kind":"internal_note"}`, 201, "")
	if note["status"] != "in_progress" {
		t.Fatal(note)
	}
	reply := call("POST", tp+"/messages", `{"body":"Answer"}`, 201, "")
	if reply["status"] != "waiting_for_user" {
		t.Fatal(reply)
	}
	call("POST", tp+"/take", "", 409, "ticket_not_takeable")
	closed := call("POST", tp+"/close", "", 200, "")
	closedAgain := call("POST", tp+"/close", "", 200, "")
	if len(closed["messages"].([]any)) != len(closedAgain["messages"].([]any)) {
		t.Fatal("close duplicated a message")
	}
	reopened := call("POST", tp+"/messages", `{"body":"Follow-up"}`, 201, "")
	if reopened["status"] != "in_progress" || reopened["closed_at"] != nil {
		t.Fatal(reopened)
	}
	call("GET", "/tickets/abc", "", 400, "invalid_request")
	call("GET", "/tickets/123", "", 404, "not_found")
}
