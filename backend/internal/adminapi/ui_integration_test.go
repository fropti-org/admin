package adminapi

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBrowserWithPostgres(t *testing.T) {
	if os.Getenv("FROPTI_ADMIN_TEST_BROWSER") != "1" {
		t.Skip("set FROPTI_ADMIN_TEST_BROWSER=1 to run Chromium integration")
	}
	db := integrationDB(t)
	block, _ := aes.NewCipher(make([]byte, 32))
	box, _ := cipher.NewGCM(block)
	a := &API{db: db, secretBox: box, log: slog.Default(), now: time.Now}
	backend := httptest.NewServer(a.routes())
	t.Cleanup(backend.Close)
	root, err := filepath.Abs("../../../frontend")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := db.Exec(ctx, `INSERT INTO tickets (owner_id,number,subject) VALUES ('before',2419,'Тестовое обращение'), ('before',2418,'Предыдущее обращение');
		INSERT INTO ticket_messages (ticket_id,kind,body) SELECT id,'user_message','<b>Проверка текста</b>' FROM tickets WHERE number=2419;
		INSERT INTO tickets (owner_id,number,subject,updated_at) SELECT 'after',n,'Тест пагинации ' || n, now() - interval '1 day' FROM generate_series(1000,1024) n`); err != nil {
		t.Fatal(err)
	}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var sql string
		switch r.URL.Path {
		case "/click":
			sql = `UPDATE user_subscription_statuses SET status='checking_payment' WHERE owner_id='before';
				UPDATE invoices SET clicked_at=now() WHERE owner_id='before' AND plan='calendar_month' AND status='open'`
		case "/unclick":
			sql = `UPDATE invoices SET clicked_at=NULL WHERE owner_id='before'`
		case "/expire":
			sql = `DELETE FROM admin_sessions`
		default:
			http.NotFound(w, r)
			return
		}
		if _, err := db.Exec(r.Context(), sql); err != nil {
			http.Error(w, err.Error(), 500)
		}
	}))
	defer fixture.Close()
	front := launchCaddy(t, ctx, root, backend.URL)
	cmd := exec.CommandContext(ctx, "python3", "../../scripts/check_ui.py")
	cmd.Env = append(os.Environ(), "FROPTI_UI_URL="+front, "FROPTI_UI_FIXTURE="+fixture.URL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("browser integration: %v\n%s", err, out)
	}
	t.Logf("\n%s", out)
}

func launchCaddy(t *testing.T, ctx context.Context, root, upstream string) string {
	t.Helper()
	bin := os.Getenv("FROPTI_CADDY")
	if bin == "" {
		bin = "caddy"
	}
	edge, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer edge.Close()
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr, innerAddr := edge.Addr().String(), inner.Addr().String()
	edge.Close()
	inner.Close()
	config, err := os.ReadFile(filepath.Join(root, "Caddyfile.example"))
	if err != nil {
		t.Fatal(err)
	}
	contents := "{\n\tadmin off\n\tauto_https disable_redirects\n\tskip_install_trust\n}\n" + strings.NewReplacer(
		":80 {", "http://"+innerAddr+" {",
		"127.0.0.1:8081", strings.TrimPrefix(upstream, "http://"),
		"/srv/fropti-admin", `"`+root+`"`,
	).Replace(string(config)) + "\nhttps://" + addr + " {\n\ttls internal\n\treverse_proxy " + innerAddr + "\n}\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "Caddyfile")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	logs, err := os.Create(filepath.Join(dir, "caddy.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	cmd := exec.CommandContext(ctx, bin, "run", "--config", path)
	cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for range 100 {
		if conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
			conn.Close()
			return "https://" + addr + "/admin"
		}
		time.Sleep(50 * time.Millisecond)
	}
	output, _ := os.ReadFile(logs.Name())
	t.Fatalf("Caddy не запустился:\n%s", output)
	return ""
}
