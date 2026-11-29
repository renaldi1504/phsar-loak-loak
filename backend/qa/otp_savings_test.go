package qa

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"phsar/internal/integ"
)

// fakeTGGateway: Telegram Gateway palsu. Nomor di noTG tidak punya Telegram (pengiriman gagal → SMS).
type fakeTGGateway struct {
	srv   *httptest.Server
	token string
	mu    sync.Mutex
	codes map[string]string
	noTG  map[string]bool
	calls int
}

func newFakeTGGateway(t *testing.T) *fakeTGGateway {
	f := &fakeTGGateway{token: "AAHqaGatewayToken_0123456789abcdef", codes: map[string]string{}, noTG: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Phone string `json:"phone_number"`
			Code  string `json:"code"`
			TTL   int    `json:"ttl"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		switch {
		case r.URL.Path != "/sendVerificationMessage":
			w.WriteHeader(404)
		case r.Header.Get("Authorization") != "Bearer "+f.token:
			_, _ = fmt.Fprint(w, `{"ok":false,"error":"ACCESS_TOKEN_INVALID"}`)
		case f.noTG[in.Phone]:
			_, _ = fmt.Fprint(w, `{"ok":false,"error":"PHONE_NUMBER_NOT_AVAILABLE"}`)
		case !strings.HasPrefix(in.Phone, "+") || len(in.Code) != 6 || in.TTL < 30:
			_, _ = fmt.Fprint(w, `{"ok":false,"error":"BAD_REQUEST"}`)
		default:
			f.codes[in.Phone] = in.Code
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"request_id":"r1","request_cost":0.01,"remaining_balance":9.5,"delivery_status":{"status":"sent","updated_at":1}}}`)
		}
	}))
	integ.Endpoints.TGGateway = f.srv.URL
	t.Cleanup(func() { f.srv.Close(); integ.Endpoints.TGGateway = integ.TGGatewayURL })
	return f
}

func (f *fakeTGGateway) code(phone string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.codes[phone]
}

func intl(local string) string { return "+855" + local[1:] }

func TestOTPSavings(t *testing.T) {
	e := getEnv(t)
	gw := newFakeTGGateway(t)
	integ.CacheTTL = 0
	t.Cleanup(func() { integ.CacheTTL = 15e9 })
	tok, acct := newAdminFull(t, e, "super_admin")
	code := func() string {
		e.sql(t, `UPDATE admin_users SET mfa_last_step = NULL WHERE user_id = (SELECT id FROM users WHERE phone = '+855' || substr($1, 2))`, acct.phone)
		return totpAt(acct.secret, 0)
	}
	t.Cleanup(func() {
		e.sql(t, `DELETE FROM integrations WHERE code = 'tg_gateway'`)
		e.sql(t, `UPDATE platform_settings SET value = '{"sms_daily_cap":0}' WHERE key = 'otp_limits'`)
	})
	newPhone := func() string { return fmt.Sprintf("0970%06d", phoneN.Add(1)) }
	older := func(phone string) { // lewati jeda 60 detik
		e.sql(t, `UPDATE otp_codes SET created_at = created_at - interval '2 minutes' WHERE phone = $1`, intl(phone))
	}

	t.Run("admin: simpan token Telegram Gateway + uji", func(t *testing.T) {
		e.call(t, "PUT", "/admin/api/integrations/tg-gateway", map[string]any{"enabled": true, "mfa_code": code()}, tok).wantErr(422, "validation", "token")
		e.call(t, "PUT", "/admin/api/integrations/tg-gateway", map[string]any{"enabled": true, "token": "bad token!", "mfa_code": code()}, tok).wantErr(422, "validation", "token")
		e.call(t, "PUT", "/admin/api/integrations/tg-gateway", map[string]any{"enabled": true, "token": gw.token}, tok).wantErr(422, "mfa_invalid", "mfa_code")
		r := e.call(t, "PUT", "/admin/api/integrations/tg-gateway", map[string]any{"enabled": true, "token": gw.token, "mfa_code": code()}, tok).want(200)
		r.eq("tg_gateway.active", "true").eq("tg_gateway.key_hint", "cdef")
		check(t, !strings.Contains(string(r.Raw), gw.token), "token tidak boleh dikirim balik")
		p := newPhone()
		e.call(t, "POST", "/admin/api/integrations/tg-gateway/test", map[string]string{"phone": p}, tok).want(200).eq("ok", "true")
		check(t, gw.code(intl(p)) == "123456", "kode uji harus terkirim ke Telegram")
	})

	t.Run("kode lewat Telegram dulu, bukan SMS", func(t *testing.T) {
		p := newPhone()
		r := e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": p}, "").want(200)
		r.eq("channel", "telegram").eq("sms_available", "true")
		check(t, e.sms.code(intl(p)) == "", "tidak boleh ada SMS")
		c := gw.code(intl(p))
		check(t, len(c) == 6, "kode Telegram: %q", c)
		e.call(t, "POST", "/v1/app/auth/otp/verify", map[string]string{"phone": p, "code": c}, "").want(200)
		check(t, e.scalar(t, `SELECT channel FROM otp_codes WHERE phone = $1`, intl(p)) == "telegram", "kanal tercatat telegram")
	})

	t.Run("nomor tanpa Telegram → otomatis SMS", func(t *testing.T) {
		p := newPhone()
		gw.mu.Lock()
		gw.noTG[intl(p)] = true
		gw.mu.Unlock()
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": p}, "").want(200).eq("channel", "sms")
		e.call(t, "POST", "/v1/app/auth/otp/verify", map[string]string{"phone": p, "code": e.sms.code(intl(p))}, "").want(200)
	})

	t.Run("minta lewat SMS setelah jeda", func(t *testing.T) {
		p := newPhone()
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": p}, "").want(200).eq("channel", "telegram")
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": p, "channel": "sms"}, "").wantErr(429, "otp_too_soon")
		older(p)
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": p, "channel": "sms"}, "").want(200).eq("channel", "sms")
		e.call(t, "POST", "/v1/app/auth/otp/verify", map[string]string{"phone": p, "code": e.sms.code(intl(p))}, "").want(200)
	})

	t.Run("hanya nomor Kamboja", func(t *testing.T) {
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": "+6281234567890"}, "").wantErr(400, "otp_country")
	})

	t.Run("batas per nomor per hari", func(t *testing.T) {
		p := newPhone()
		e.sql(t, `INSERT INTO otp_codes (phone, code_hash, purpose, channel, expires_at, created_at)
			SELECT $1, 'x', 'login', 'telegram', now() - interval '3 hours', now() - (g || ' hours')::interval FROM generate_series(2, 11) g`, intl(p))
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": p}, "").wantErr(429, "otp_rate_limited")
	})

	t.Run("batas per IP (alamat publik)", func(t *testing.T) {
		ip := "203.0.113.77"
		for i := 0; i < 10; i++ {
			e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": newPhone()}, "", "X-Forwarded-For", ip).want(200)
		}
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": newPhone()}, "", "X-Forwarded-For", ip).wantErr(429, "otp_rate_limited")
		// IP lain tetap boleh; IP lokal/LAN tidak dibatasi (proxy salah atur tidak mengunci semua orang)
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": newPhone()}, "", "X-Forwarded-For", "203.0.113.78").want(200)
	})

	t.Run("batas SMS harian: peringatan 80% lalu SMS ditolak, Telegram tetap jalan", func(t *testing.T) {
		v := e.call(t, "GET", "/admin/api/integrations", nil, tok).want(200)
		var today int
		fmt.Sscan(v.str("otp_limits.sms_today"), &today)
		e.call(t, "PUT", "/admin/api/integrations/otp-limits", map[string]any{"sms_daily_cap": -1}, tok).wantErr(422, "validation", "sms_daily_cap")
		e.call(t, "PUT", "/admin/api/integrations/otp-limits", map[string]any{"sms_daily_cap": today + 1}, tok).want(200).eq("otp_limits.sms_daily_cap", fmt.Sprint(today+1))
		noTG := func() string {
			p := newPhone()
			gw.mu.Lock()
			gw.noTG[intl(p)] = true
			gw.mu.Unlock()
			return p
		}
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": noTG()}, "").want(200).eq("channel", "sms")
		check(t, e.scalar(t, `SELECT count(*) FROM notifications n JOIN users u ON u.id = n.user_id WHERE n.kind = 'admin.sms_cap' AND u.phone = $1`, intl(acct.phone)) == "1",
			"super admin harus dapat 1 peringatan")
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": noTG()}, "").wantErr(429, "sms_cap_reached")
		p := newPhone()
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": p, "channel": "sms"}, "").wantErr(429, "sms_cap_reached")
		older(p)
		e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": p}, "").want(200).eq("channel", "telegram")
		check(t, e.scalar(t, `SELECT count(*) FROM notifications n JOIN users u ON u.id = n.user_id WHERE n.kind = 'admin.sms_cap' AND u.phone = $1`, intl(acct.phone)) == "1",
			"peringatan hanya sekali sehari")
	})

	t.Run("sesi bergeser: refresh memperpanjang", func(t *testing.T) {
		p := newPhone()
		r := e.call(t, "POST", "/v1/app/auth/otp/request", map[string]string{"phone": p}, "").want(200)
		_ = r
		v := e.call(t, "POST", "/v1/app/auth/otp/verify", map[string]string{"phone": p, "code": gw.code(intl(p))}, "").want(200)
		e.sql(t, `UPDATE sessions SET expires_at = now() + interval '1 day' WHERE user_id = (SELECT id FROM users WHERE phone = $1)`, intl(p))
		e.call(t, "POST", "/v1/app/auth/refresh", map[string]string{"refresh_token": v.str("refresh_token")}, "").want(200)
		check(t, e.scalar(t, `SELECT expires_at > now() + interval '89 days' FROM sessions WHERE user_id = (SELECT id FROM users WHERE phone = $1)`, intl(p)) == "true",
			"sesi aplikasi harus diperpanjang 90 hari")
	})
}
