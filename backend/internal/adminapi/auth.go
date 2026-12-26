package adminapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"image/png"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/argon2"
)

const (
	admin         = "admin"
	sessionCookie = "admin_session"
	preauthCookie = "admin_preauth"
	sessionTTL    = 7 * 24 * time.Hour
	preauthTTL    = 5 * time.Minute
	blockFor      = 30 * time.Second
	argonPrefix   = "$argon2id$v=19$m=19456,t=2,p=1$"
)

var (
	passwordPattern = regexp.MustCompile(`^[\x20-\x7e]{12,64}$`)
	codePattern     = regexp.MustCompile(`^[0-9]{6}$`)
	badCredentials  = fail(401, "invalid_credentials", "Неверный логин или пароль.")
	badTOTP         = fail(401, "invalid_totp", "Неверный одноразовый код.")
	preauthRequired = fail(401, "preauth_required", "Сначала войдите с паролем.")
)

type adminSession struct {
	Login   string    `json:"login"`
	Expires time.Time `json:"expires_at"`
}

func passwordKey(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 2, 19456, 1, 32)
}

func hashPassword(password string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	enc := base64.RawStdEncoding
	return argonPrefix + enc.EncodeToString(salt) + "$" + enc.EncodeToString(passwordKey(password, salt))
}

func verifyPassword(password, encoded string) (bool, error) {
	if encoded == "" { // Dummy work for an uninitialized account.
		_ = passwordKey(password, make([]byte, 16))
		return false, nil
	}
	value, prefixOK := strings.CutPrefix(encoded, argonPrefix)
	saltPart, keyPart, ok := strings.Cut(value, "$")
	salt, saltErr := base64.RawStdEncoding.DecodeString(saltPart)
	key, keyErr := base64.RawStdEncoding.DecodeString(keyPart)
	if !prefixOK || !ok || saltErr != nil || keyErr != nil || len(salt) != 16 || len(key) != 32 {
		return false, errors.New("invalid moderator password hash")
	}
	return subtle.ConstantTimeCompare(passwordKey(password, salt), key) == 1, nil
}

func (a *API) sealSecret(secret string) []byte {
	nonce := make([]byte, a.secretBox.NonceSize())
	_, _ = rand.Read(nonce)
	return a.secretBox.Seal(nonce, nonce, []byte(secret), nil)
}

func (a *API) checkTOTP(ciphertext []byte, code string, now time.Time) (bool, error) {
	n := a.secretBox.NonceSize()
	if len(ciphertext) < n {
		return false, errors.New("invalid moderator TOTP ciphertext")
	}
	secret, err := a.secretBox.Open(nil, ciphertext[:n], ciphertext[n:], nil)
	if err != nil {
		return false, err
	}
	return totp.ValidateCustom(code, string(secret), now, totp.ValidateOpts{Period: 30, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
}

func clientIP(r *http.Request, trustProxy bool) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return netip.IPv4Unspecified()
	}
	peer = peer.Unmap().WithZone("")
	if trustProxy && (peer.IsPrivate() || peer.IsLoopback()) {
		// The trusted edge proxy must replace X-Forwarded-For with the client address.
		if forwarded, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("X-Forwarded-For"))); err == nil {
			return forwarded.Unmap().WithZone("")
		}
	}
	return peer
}

type attempt struct {
	ctx   context.Context
	tx    pgx.Tx
	ip    netip.Addr
	now   time.Time
	count int
}

func throttled(seconds int) *problem {
	p := fail(429, "rate_limited", "Слишком много попыток. Попробуйте позже.")
	p.Details = map[string]any{"retry_after_seconds": seconds}
	return p
}

func (x attempt) failure(p *problem) (*problem, error) {
	if _, err := x.tx.Exec(x.ctx, `INSERT INTO admin_login_attempts (ip, attempted_at) VALUES ($1, $2)`, x.ip, x.now); err != nil {
		return nil, err
	}
	if x.count >= 2 {
		return throttled(30), nil
	}
	return p, nil
}

func (x attempt) reset() error {
	_, err := x.tx.Exec(x.ctx, `DELETE FROM admin_login_attempts WHERE ip = $1`, x.ip)
	return err
}

// Serialize the check, outcome and counter update for each IP. An expected
// authentication failure commits the attempt before becoming an HTTP error.
func (a *API) limited(r *http.Request, fn func(attempt) (*problem, error)) error {
	ctx := r.Context()
	ip := clientIP(r, a.trustProxy)
	var result *problem
	err := a.transaction(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 920126))`, ip.String()); err != nil {
			return err
		}
		x := attempt{ctx: ctx, tx: tx, ip: ip, now: a.now()}
		var last *time.Time
		if err := tx.QueryRow(ctx, `SELECT count(*), max(attempted_at) FROM
			(SELECT attempted_at FROM admin_login_attempts WHERE ip = $1 ORDER BY id DESC LIMIT 3) AS recent`, ip).Scan(&x.count, &last); err != nil {
			return err
		}
		if x.count >= 3 {
			if left := last.Add(blockFor).Sub(x.now); left > 0 {
				result = throttled(min(30, int((left+time.Second-1)/time.Second)))
				return nil
			}
			if err := x.reset(); err != nil {
				return err
			}
			x.count = 0
		}
		var err error
		result, err = fn(x)
		return err
	})
	if err != nil {
		return err
	}
	if result != nil {
		return result
	}
	return nil
}

func (a *API) registrationStatus(w http.ResponseWriter, r *http.Request) error {
	state := "none"
	var login *string
	var confirmed bool
	err := a.db.QueryRow(r.Context(), `SELECT login, totp_confirmed FROM moderators WHERE login = 'admin'`).Scan(&login, &confirmed)
	if err == nil {
		state = "pending_totp"
		if confirmed {
			state = "completed"
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	writeJSON(w, 200, map[string]any{"login": login, "state": state, "registration_available": !confirmed})
	return nil
}

func lockBootstrap(x attempt) error {
	_, err := x.tx.Exec(x.ctx, `SELECT pg_advisory_xact_lock(764280812094)`)
	return err
}

func (a *API) createAccount(w http.ResponseWriter, r *http.Request) error {
	f, err := fields(w, r, []string{"password"}, nil)
	if err != nil || !passwordPattern.MatchString(f["password"]) {
		return invalid
	}
	var key *otp.Key
	var qr bytes.Buffer
	status := 201
	err = a.limited(r, func(x attempt) (*problem, error) {
		if err := lockBootstrap(x); err != nil {
			return nil, err
		}
		var confirmed bool
		err := x.tx.QueryRow(x.ctx, `SELECT totp_confirmed FROM moderators WHERE login = 'admin' FOR UPDATE`).Scan(&confirmed)
		if err == nil {
			if confirmed {
				return fail(409, "account_already_exists", "Аккаунт уже зарегистрирован."), nil
			}
			status = 200
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		key, err = totp.Generate(totp.GenerateOpts{Issuer: "Fropti Admin", AccountName: admin, SecretSize: 20})
		if err != nil {
			return nil, err
		}
		img, err := key.Image(192, 192)
		if err != nil {
			return nil, err
		}
		if err := png.Encode(&qr, img); err != nil {
			return nil, err
		}
		if _, err = x.tx.Exec(x.ctx, `INSERT INTO moderators (login, password_hash, totp_secret) VALUES ('admin', $1, $2)
			ON CONFLICT (login) DO UPDATE SET password_hash = EXCLUDED.password_hash, totp_secret = EXCLUDED.totp_secret`,
			hashPassword(f["password"]), a.sealSecret(key.Secret())); err != nil {
			return nil, err
		}
		_, err = x.tx.Exec(x.ctx, `DELETE FROM admin_sessions WHERE login = 'admin'`)
		return nil, err
	})
	if err != nil {
		return err
	}
	secret := key.Secret()
	groups := make([]string, 0, len(secret)/4)
	for i := 0; i < len(secret); i += 4 {
		groups = append(groups, secret[i:min(i+4, len(secret))])
	}
	writeJSON(w, status, map[string]string{
		"login": admin, "otpauth_uri": key.URL(), "secret": strings.Join(groups, " "),
		"qr_png_base64": base64.StdEncoding.EncodeToString(qr.Bytes()),
	})
	return nil
}

func readCode(w http.ResponseWriter, r *http.Request) (string, error) {
	f, err := fields(w, r, []string{"code"}, nil)
	if err != nil || !codePattern.MatchString(f["code"]) {
		return "", invalid
	}
	return f["code"], nil
}

func issueToken(x attempt, kind string, ttl time.Duration) (string, time.Time, error) {
	random := make([]byte, 32)
	_, _ = rand.Read(random)
	token := base64.RawURLEncoding.EncodeToString(random)
	hash := sha256.Sum256([]byte(token))
	expires := x.now.Add(ttl)
	if _, err := x.tx.Exec(x.ctx, `DELETE FROM admin_sessions WHERE expires_at <= $1`, x.now); err != nil {
		return "", time.Time{}, err
	}
	_, err := x.tx.Exec(x.ctx, `INSERT INTO admin_sessions (token_hash, login, kind, expires_at) VALUES ($1, 'admin', $2, $3)`, hash[:], kind, expires)
	return token, expires, err
}

func setCookie(w http.ResponseWriter, name, token string, ttl time.Duration) {
	maxAge := int(ttl / time.Second)
	if maxAge == 0 {
		maxAge = -1
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: token, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: maxAge})
}

func cookieHash(r *http.Request, name string) []byte {
	c, err := r.Cookie(name)
	if err != nil || len(c.Value) != 43 {
		return nil
	}
	h := sha256.Sum256([]byte(c.Value))
	return h[:]
}

func (a *API) confirmRegistration(w http.ResponseWriter, r *http.Request) error {
	code, err := readCode(w, r)
	if err != nil {
		return err
	}
	var token string
	var expires time.Time
	err = a.limited(r, func(x attempt) (*problem, error) {
		if err := lockBootstrap(x); err != nil {
			return nil, err
		}
		var cipherText []byte
		var confirmed bool
		err := x.tx.QueryRow(x.ctx, `SELECT totp_secret, totp_confirmed FROM moderators WHERE login = 'admin' FOR UPDATE`).Scan(&cipherText, &confirmed)
		if errors.Is(err, pgx.ErrNoRows) || confirmed {
			return fail(409, "registration_not_pending", "Нет незавершённой регистрации."), nil
		}
		if err != nil {
			return nil, err
		}
		valid, err := a.checkTOTP(cipherText, code, x.now)
		if err != nil {
			return nil, err
		}
		if !valid {
			return x.failure(badTOTP)
		}
		if _, err := x.tx.Exec(x.ctx, `UPDATE moderators SET totp_confirmed = true WHERE login = 'admin'`); err != nil {
			return nil, err
		}
		if err := x.reset(); err != nil {
			return nil, err
		}
		token, expires, err = issueToken(x, "session", sessionTTL)
		return nil, err
	})
	if err != nil {
		return err
	}
	setCookie(w, sessionCookie, token, sessionTTL)
	writeJSON(w, 200, adminSession{admin, expires})
	return nil
}

func (a *API) login(w http.ResponseWriter, r *http.Request) error {
	f, err := fields(w, r, []string{"password"}, []string{"login"})
	if err != nil || !passwordPattern.MatchString(f["password"]) {
		return invalid
	}
	login, supplied := f["login"]
	if !supplied {
		login = admin
	}
	var token string
	err = a.limited(r, func(x attempt) (*problem, error) {
		var hash string
		var confirmed bool
		err := x.tx.QueryRow(x.ctx, `SELECT password_hash, totp_confirmed FROM moderators WHERE login = 'admin' FOR SHARE`).Scan(&hash, &confirmed)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		correct, err := verifyPassword(f["password"], hash)
		if err != nil {
			return nil, err
		}
		if login != admin || !correct || !confirmed {
			return x.failure(badCredentials)
		}
		token, _, err = issueToken(x, "preauth", preauthTTL)
		return nil, err
	})
	if err != nil {
		return err
	}
	setCookie(w, preauthCookie, token, preauthTTL)
	writeJSON(w, 200, map[string]string{"login": admin})
	return nil
}

func (a *API) loginTotp(w http.ResponseWriter, r *http.Request) error {
	code, err := readCode(w, r)
	if err != nil {
		return err
	}
	hash := cookieHash(r, preauthCookie)
	var token string
	var expires time.Time
	err = a.limited(r, func(x attempt) (*problem, error) {
		if hash == nil {
			return preauthRequired, nil
		}
		var cipherText []byte
		err := x.tx.QueryRow(x.ctx, `SELECT totp_secret FROM moderators WHERE login = 'admin' AND totp_confirmed FOR SHARE`).Scan(&cipherText)
		if errors.Is(err, pgx.ErrNoRows) {
			return preauthRequired, nil
		}
		if err != nil {
			return nil, err
		}
		var exists bool
		err = x.tx.QueryRow(x.ctx, `SELECT true FROM admin_sessions WHERE token_hash = $1 AND kind = 'preauth' AND expires_at > $2 FOR UPDATE`, hash, x.now).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return preauthRequired, nil
		}
		if err != nil {
			return nil, err
		}
		valid, err := a.checkTOTP(cipherText, code, x.now)
		if err != nil {
			return nil, err
		}
		if !valid {
			return x.failure(badTOTP)
		}
		if _, err := x.tx.Exec(x.ctx, `DELETE FROM admin_sessions WHERE token_hash = $1`, hash); err != nil {
			return nil, err
		}
		if err := x.reset(); err != nil {
			return nil, err
		}
		token, expires, err = issueToken(x, "session", sessionTTL)
		return nil, err
	})
	if err != nil {
		return err
	}
	setCookie(w, sessionCookie, token, sessionTTL)
	setCookie(w, preauthCookie, "", 0)
	writeJSON(w, 200, adminSession{admin, expires})
	return nil
}

func (a *API) readSession(r *http.Request) (adminSession, error) {
	var s adminSession
	hash := cookieHash(r, sessionCookie)
	if hash == nil {
		return s, unauthorized
	}
	var confirmed bool
	err := a.db.QueryRow(r.Context(), `SELECT s.login, s.expires_at, m.totp_confirmed
		FROM admin_sessions s JOIN moderators m USING (login)
		WHERE s.token_hash = $1 AND s.kind = 'session' AND s.expires_at > $2`, hash, a.now()).Scan(&s.Login, &s.Expires, &confirmed)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, unauthorized
	}
	if err != nil {
		return s, err
	}
	if !confirmed {
		return s, fail(403, "admin_totp_not_confirmed", "Подтвердите двухфакторную аутентификацию.")
	}
	scanTime(&s.Expires)
	return s, nil
}

func (a *API) logout(w http.ResponseWriter, r *http.Request) error {
	session, preauth := cookieHash(r, sessionCookie), cookieHash(r, preauthCookie)
	if session != nil || preauth != nil {
		_, err := a.db.Exec(r.Context(), `DELETE FROM admin_sessions WHERE (token_hash = $1 AND kind = 'session') OR (token_hash = $2 AND kind = 'preauth')`, session, preauth)
		if err != nil {
			return err
		}
	}
	setCookie(w, sessionCookie, "", 0)
	setCookie(w, preauthCookie, "", 0)
	w.WriteHeader(204)
	return nil
}
