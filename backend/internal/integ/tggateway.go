package integ

// Kode login lewat Telegram (Telegram Gateway API, gateway.telegram.org) — sekitar $0.01 per kode terkirim,
// jauh lebih murah dari SMS. Kode dikirim ke akun Telegram milik nomor HP itu; kalau nomor tidak punya
// Telegram / pengiriman gagal, paket auth jatuh ke SMS. Token diatur super admin (Admin → Integrasi).
// Juga di sini: batas total SMS per hari (platform_settings 'otp_limits').

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"phsar/internal/platform/db"
)

const TGGatewayURL = "https://gatewayapi.telegram.org"

// ErrTGGatewayOff: Telegram Gateway belum diaktifkan.
var ErrTGGatewayOff = errors.New("telegram gateway belum diaktifkan")

var tgTokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{20,200}$`)

// DefaultSMSDailyCap: batas SMS kode login per hari (seluruh Phsar) kalau super admin belum mengatur.
const DefaultSMSDailyCap = 300

func (s *Store) readTGGateway(ctx context.Context, q querier) (bool, string, error) {
	r, err := readRow(ctx, q, "tg_gateway")
	if err != nil || !r.enabled || r.secret == nil {
		return false, "", err
	}
	key, err := s.open(r, "tg_gateway")
	if err != nil {
		return false, "", err
	}
	return len(key) > 0, string(key), nil
}

// TelegramOTPEnabled: kode login boleh dikirim lewat Telegram.
func (s *Store) TelegramOTPEnabled(ctx context.Context) bool { return s.load(ctx).tgOn }

// SendTelegramCode mengirim kode (dibuat Phsar sendiri) ke akun Telegram nomor itu. Error = tidak terkirim
// (mis. nomor tanpa Telegram) — pemanggil boleh jatuh ke SMS.
func (s *Store) SendTelegramCode(ctx context.Context, phone, code string, ttl time.Duration) error {
	st := s.load(ctx)
	if !st.tgOn {
		return ErrTGGatewayOff
	}
	_, err := s.tgSend(ctx, st.tgKey, phone, code, ttl)
	s.RecordUsage(ctx, Usage{Provider: "tg_gateway", Purpose: "otp", Units: 1, Err: err})
	return err
}

type tgStatus struct {
	RequestID string  `json:"request_id"`
	Cost      float64 `json:"request_cost"`
	Balance   float64 `json:"remaining_balance"`
}

func (s *Store) tgSend(ctx context.Context, token, phone, code string, ttl time.Duration) (tgStatus, error) {
	var st tgStatus
	secs := int(ttl.Seconds())
	if secs < 30 {
		secs = 30
	}
	if secs > 3600 {
		secs = 3600
	}
	body, _ := json.Marshal(map[string]any{"phone_number": "+" + strings.TrimPrefix(phone, "+"), "code": code, "ttl": secs})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url(s.TGGatewayURL, Endpoints.TGGateway)+"/sendVerificationMessage", strings.NewReader(string(body)))
	if err != nil {
		return st, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := s.client().Do(req)
	if err != nil {
		return st, fmt.Errorf("telegram gateway: tidak bisa menghubungi server: %w", redact(err, token))
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var out struct {
		OK     bool     `json:"ok"`
		Error  string   `json:"error"`
		Result tgStatus `json:"result"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return st, fmt.Errorf("telegram gateway: HTTP %d: %s", res.StatusCode, trunc(string(raw)))
	}
	if !out.OK {
		return st, fmt.Errorf("telegram gateway: %s", trunc(out.Error))
	}
	return out.Result, nil
}

// ---- tampilan & perubahan oleh super admin ----

type TGGatewayView struct {
	Enabled    bool        `json:"enabled"`
	Active     bool        `json:"active"`
	KeySet     bool        `json:"key_set"`
	KeyHint    string      `json:"key_hint"`
	VerifiedAt *time.Time  `json:"verified_at"`
	LastTest   *TestResult `json:"last_test"`
}

type OTPLimitsView struct {
	SMSDailyCap int `json:"sms_daily_cap"` // 0 = tanpa batas
	SMSToday    int `json:"sms_today"`
	TGToday     int `json:"telegram_today"`
}

func (s *Store) tgView(ctx context.Context, st *state) (TGGatewayView, OTPLimitsView, error) {
	var g TGGatewayView
	var l OTPLimitsView
	r, err := readRow(ctx, s.Pool, "tg_gateway")
	if err != nil {
		return g, l, err
	}
	g = TGGatewayView{Enabled: r.enabled, Active: st.tgOn, KeySet: r.hint != "", KeyHint: r.hint, VerifiedAt: r.verified, LastTest: r.last}
	l.SMSDailyCap = s.SMSDailyCap(ctx)
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE channel = 'sms'), count(*) FILTER (WHERE channel = 'telegram')
		FROM otp_codes WHERE created_at >= date_trunc('day', now() AT TIME ZONE 'Asia/Phnom_Penh') AT TIME ZONE 'Asia/Phnom_Penh'`).Scan(&l.SMSToday, &l.TGToday); err != nil {
		return g, l, err
	}
	return g, l, nil
}

type TGGatewayInput struct {
	Enabled bool    `json:"enabled"`
	Token   *string `json:"token"` // kosong = tidak diubah
	Clear   bool    `json:"clear"`
}

func (s *Store) SaveTGGateway(ctx context.Context, actorID string, in TGGatewayInput) error {
	defer s.Invalidate()
	key := strings.TrimSpace(deref(in.Token))
	if key != "" && !tgTokenRe.MatchString(key) {
		return FieldError{"token", "token looks wrong (gateway.telegram.org → Account → API → Copy token)"}
	}
	var sealed []byte
	var hint string
	if key != "" {
		var err error
		if sealed, err = s.Box.Seal([]byte(key), aad("tg_gateway")); err != nil {
			return err
		}
		hint = hintOf(key)
	}
	return db.WithActor(ctx, s.Pool, actorID, "admin", "", func(tx pgx.Tx) error {
		if in.Clear {
			if _, err := tx.Exec(ctx, `UPDATE integrations SET secret_enc = NULL, secret_hint = NULL, verified_at = NULL, enabled = false, updated_by = $1 WHERE code = 'tg_gateway'`, actorID); err != nil {
				return err
			}
			if in.Enabled {
				return FieldError{"token", "enter the Telegram Gateway token before turning it on"}
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO integrations (code, enabled, config, secret_enc, secret_hint, updated_by)
			VALUES ('tg_gateway', $1, '{}', $2, nullif($3, ''), $4)
			ON CONFLICT (code) DO UPDATE SET enabled = EXCLUDED.enabled,
				secret_enc = coalesce(EXCLUDED.secret_enc, integrations.secret_enc),
				secret_hint = coalesce(EXCLUDED.secret_hint, integrations.secret_hint),
				verified_at = CASE WHEN EXCLUDED.secret_enc IS NOT NULL THEN NULL ELSE integrations.verified_at END,
				updated_by = EXCLUDED.updated_by`, in.Enabled, sealed, hint, actorID); err != nil {
			return err
		}
		if in.Enabled {
			r, err := readRow(ctx, tx, "tg_gateway")
			if err != nil {
				return err
			}
			if r.secret == nil {
				return FieldError{"token", "enter the Telegram Gateway token before turning it on"}
			}
		}
		return nil
	})
}

// TestTGGateway mengirim kode uji ke nomor HP (gratis kalau nomor itu pemilik akun Gateway).
func (s *Store) TestTGGateway(ctx context.Context, actorID, phone string) (TestResult, error) {
	r, err := readRow(ctx, s.Pool, "tg_gateway")
	if err != nil {
		return TestResult{}, err
	}
	key, err := s.open(r, "tg_gateway")
	if err != nil {
		return TestResult{}, err
	}
	if len(key) == 0 {
		return TestResult{}, FieldError{"token", "enter the Telegram Gateway token first"}
	}
	res := TestResult{At: time.Now().UTC()}
	st, err := s.tgSend(ctx, string(key), phone, "123456", 5*time.Minute)
	s.RecordUsage(ctx, Usage{Provider: "tg_gateway", Purpose: "test", Units: 1, Err: err})
	if err != nil {
		res.Message = err.Error()
	} else {
		res.OK = true
		res.Message = fmt.Sprintf("Code 123456 sent to %s on Telegram (cost $%.3f, balance $%.2f).", phone, st.Cost, st.Balance)
	}
	return res, s.saveTest(ctx, actorID, "tg_gateway", res)
}

// SMSDailyCap: batas total SMS kode login per hari untuk seluruh Phsar (0 = tanpa batas).
func (s *Store) SMSDailyCap(ctx context.Context) int {
	var raw []byte
	err := s.Pool.QueryRow(ctx, `SELECT value FROM platform_settings WHERE key = 'otp_limits'`).Scan(&raw)
	if err != nil {
		return DefaultSMSDailyCap
	}
	var v struct {
		SMSDailyCap *int `json:"sms_daily_cap"`
	}
	if json.Unmarshal(raw, &v) != nil || v.SMSDailyCap == nil {
		return DefaultSMSDailyCap
	}
	return *v.SMSDailyCap
}

func (s *Store) SaveOTPLimits(ctx context.Context, actorID string, cap int) error {
	if cap < 0 || cap > 100000 {
		return FieldError{"sms_daily_cap", "0–100000 (0 = no limit)"}
	}
	val, _ := json.Marshal(map[string]int{"sms_daily_cap": cap})
	return db.WithActor(ctx, s.Pool, actorID, "admin", "", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO platform_settings (key, value) VALUES ('otp_limits', $1)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, val)
		return err
	})
}
