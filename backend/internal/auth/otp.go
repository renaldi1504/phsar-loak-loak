package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"phsar/internal/platform/db"
)

const (
	otpTTL         = 5 * time.Minute
	otpCooldown    = 60 * time.Second
	otpMaxPerHour  = 5
	otpMaxPerDay   = 10 // per nomor
	otpIPPerHour   = 10 // per alamat IP (semua nomor)
	otpIPPerDay    = 30
	otpMaxAttempts = 5
	otpCapWarnPct  = 80 // notifikasi super admin saat SMS hari ini mencapai 80% batas harian
)

// Kanal pengiriman kode.
const (
	ChannelTelegram = "telegram"
	ChannelSMS      = "sms"
)

var (
	ErrOTPTooSoon   = errors.New("tunggu sebentar sebelum minta kode lagi")
	ErrOTPTooMany   = errors.New("terlalu banyak permintaan kode, coba lagi nanti")
	ErrOTPInvalid   = errors.New("kode salah atau sudah kedaluwarsa")
	ErrOTPExhausted = errors.New("terlalu banyak percobaan, minta kode baru")
	ErrSMSFailed    = errors.New("SMS tidak bisa dikirim sekarang, coba lagi atau pakai Telegram")
	ErrSMSCap       = errors.New("kuota SMS hari ini habis, masuk lewat Telegram / Google / Facebook")
	ErrOTPCountry   = errors.New("kode login hanya untuk nomor Kamboja (+855)")
)

// TelegramCoder: pengirim kode login lewat Telegram Gateway + batas SMS harian (diatur super admin).
type TelegramCoder interface {
	TelegramOTPEnabled(ctx context.Context) bool
	SendTelegramCode(ctx context.Context, phone, code string, ttl time.Duration) error
	SMSDailyCap(ctx context.Context) int
}

// UseTelegramCoder memasang Telegram Gateway (kode login lebih murah dari SMS).
func (s *Service) UseTelegramCoder(t TelegramCoder) { s.tgc = t }

// PhoneLoginEnabled: login dengan nomor HP tersedia (kode lewat Telegram dan/atau SMS).
func (s *Service) PhoneLoginEnabled(ctx context.Context) bool {
	return s.SMSEnabled(ctx) || s.telegramOTP(ctx)
}

func (s *Service) telegramOTP(ctx context.Context) bool {
	return s.tgc != nil && s.tgc.TelegramOTPEnabled(ctx)
}

// SMSSender mengirim SMS. Provider sungguhan (lokal Kamboja / Twilio) ditambahkan nanti.
type SMSSender interface {
	Send(ctx context.Context, phone, text string) error
}

// SetSMSSender mengganti pengirim SMS (dipakai test QA untuk menangkap kode OTP). Mengalahkan UseSMSGateway.
func (s *Service) SetSMSSender(x SMSSender) { s.sms, s.smsSet = x, true }

// SMSGateway: provider SMS yang diatur super admin (PlasGate / log / mati).
type SMSGateway interface {
	SMSSender
	SMSEnabled(ctx context.Context) bool
}

// UseSMSGateway memasang provider SMS dari pengaturan admin.
func (s *Service) UseSMSGateway(g SMSGateway) { s.gw = g }

// SMSEnabled: login dengan kode SMS tersedia saat ini.
func (s *Service) SMSEnabled(ctx context.Context) bool {
	switch {
	case s.smsSet:
		return true
	case s.gw != nil:
		return s.gw.SMSEnabled(ctx)
	}
	return s.cfg.SMSProvider != "off"
}

func (s *Service) smsSender() SMSSender {
	if s.gw != nil && !s.smsSet {
		return s.gw
	}
	return s.sms
}

// LogSMSSender: hanya untuk pengembangan — kode OTP ditulis ke log server.
type LogSMSSender struct{ log *slog.Logger }

func (l LogSMSSender) Send(_ context.Context, phone, text string) error {
	l.log.Warn("SMS (mode log, tidak benar-benar dikirim)", "to", phone, "text", text)
	return nil
}

var otpText = map[string]string{
	"en": "Phsar code: %s. Valid for 5 minutes. Do not share it with anyone.",
	"km": "លេខកូដ Phsar៖ %s។ មានសុពលភាព 5 នាទី។ កុំប្រាប់អ្នកណាម្នាក់។",
	"zh": "Phsar 验证码：%s，5 分钟内有效。请勿告诉任何人。",
}

// RequestOTP mengirim kode 6 digit ke nomor HP. Hemat SMS: kalau Telegram Gateway aktif, kode dikirim ke
// Telegram nomor itu dulu; SMS hanya cadangan (nomor tanpa Telegram) atau kalau pengguna minta (channel "sms").
// Mengembalikan nomor ternormalisasi dan kanal yang dipakai.
func (s *Service) RequestOTP(ctx context.Context, rawPhone, lang, want string, c ClientInfo) (string, string, error) {
	phone, err := NormalizePhone(rawPhone)
	if err != nil {
		return "", "", err
	}
	if !strings.HasPrefix(phone, "+855") {
		return "", "", ErrOTPCountry
	}
	var last *time.Time
	var lastHour, lastDay int
	if err := s.pool.QueryRow(ctx, `
		SELECT max(created_at), count(*) FILTER (WHERE created_at > now() - interval '1 hour'), count(*)
		FROM otp_codes WHERE phone = $1 AND purpose = 'login' AND created_at > now() - interval '24 hours'`, phone).Scan(&last, &lastHour, &lastDay); err != nil {
		return "", "", err
	}
	if last != nil && s.now().Sub(*last) < otpCooldown {
		return "", "", ErrOTPTooSoon
	}
	if lastHour >= otpMaxPerHour || lastDay >= otpMaxPerDay {
		s.recordAttempt(ctx, phone, c, false, "otp_rate_limited")
		return "", "", ErrOTPTooMany
	}
	ip := c.ipOrNil()
	// Batas per IP hanya untuk alamat publik: kalau proxy salah atur (semua orang tampak dari IP Docker/LAN),
	// pembeli tidak ikut terkunci bersama.
	if ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate() {
		var ipHour, ipDay int
		if err := s.pool.QueryRow(ctx, `
			SELECT count(*) FILTER (WHERE created_at > now() - interval '1 hour'), count(*)
			FROM otp_codes WHERE ip = $1 AND created_at > now() - interval '24 hours'`, ip).Scan(&ipHour, &ipDay); err != nil {
			return "", "", err
		}
		if ipHour >= otpIPPerHour || ipDay >= otpIPPerDay {
			s.recordAttempt(ctx, phone, c, false, "otp_ip_limited")
			return "", "", ErrOTPTooMany
		}
	}
	code := randomDigits(6)
	channel := ChannelSMS
	if want != ChannelSMS && s.telegramOTP(ctx) {
		channel = ChannelTelegram
	}
	var id string
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO otp_codes (phone, code_hash, purpose, channel, expires_at, ip) VALUES ($1, $2, 'login', $3, $4, $5) RETURNING id`,
		phone, s.otpHash(phone, code), channel, s.now().Add(otpTTL), ip).Scan(&id); err != nil {
		return "", "", err
	}
	drop := func() { _, _ = s.pool.Exec(ctx, `DELETE FROM otp_codes WHERE id = $1`, id) }
	if channel == ChannelTelegram {
		err := s.tgc.SendTelegramCode(ctx, phone, code, otpTTL)
		if err == nil {
			return phone, channel, nil
		}
		s.log.Warn("kode Telegram tidak terkirim, coba SMS", "err", err)
		if !s.SMSEnabled(ctx) {
			drop()
			return "", "", ErrSMSFailed
		}
		channel = ChannelSMS
		if _, err := s.pool.Exec(ctx, `UPDATE otp_codes SET channel = 'sms' WHERE id = $1`, id); err != nil {
			drop()
			return "", "", err
		}
	}
	if !s.SMSEnabled(ctx) {
		drop()
		return "", "", ErrSMSFailed
	}
	if err := s.checkSMSCap(ctx, id); err != nil {
		drop()
		return "", "", err
	}
	tmpl, ok := otpText[lang]
	if !ok {
		tmpl = otpText["en"]
	}
	if err := s.smsSender().Send(ctx, phone, sprintf(tmpl, code)); err != nil {
		s.log.Error("SMS OTP gagal dikirim", "err", err)
		drop()
		return "", "", ErrSMSFailed
	}
	return phone, channel, nil
}

// checkSMSCap: batas total SMS kode login per hari (zona Phnom Penh) untuk seluruh Phsar. Baris kode ini
// sendiri (self) ikut terhitung. Saat 80% terlampaui, super admin diberi tahu sekali sehari.
func (s *Service) checkSMSCap(ctx context.Context, self string) error {
	if s.tgc == nil {
		return nil
	}
	limit := s.tgc.SMSDailyCap(ctx)
	if limit <= 0 {
		return nil
	}
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM otp_codes WHERE channel = 'sms' AND id <> $1
		AND created_at >= date_trunc('day', now() AT TIME ZONE 'Asia/Phnom_Penh') AT TIME ZONE 'Asia/Phnom_Penh'`, self).Scan(&n); err != nil {
		return err
	}
	if n >= limit {
		return ErrSMSCap
	}
	if (n+1)*100 >= limit*otpCapWarnPct {
		_, err := s.pool.Exec(ctx, `
			SELECT notify_admins('integration.configure', 'admin.sms_cap', jsonb_build_object('note', $1::text), '#/integrations')
			WHERE NOT EXISTS (SELECT 1 FROM notifications WHERE kind = 'admin.sms_cap'
				AND created_at >= date_trunc('day', now() AT TIME ZONE 'Asia/Phnom_Penh') AT TIME ZONE 'Asia/Phnom_Penh')`,
			fmt.Sprintf("%d/%d", n+1, limit))
		if err != nil {
			s.log.Warn("notifikasi batas SMS gagal", "err", err)
		}
	}
	return nil
}

// VerifyOTP memeriksa kode lalu membuat sesi. User baru dibuat otomatis.
func (s *Service) VerifyOTP(ctx context.Context, rawPhone, code, audience, lang string, c ClientInfo) (TokenPair, error) {
	phone, err := NormalizePhone(rawPhone)
	if err != nil {
		return TokenPair{}, err
	}
	var pair TokenPair
	var failReason string
	notAdmin := false
	err = db.WithActor(ctx, s.pool, "", "system", "", func(tx pgx.Tx) error {
		var id, hash string
		var attempts int
		err := tx.QueryRow(ctx, `
			SELECT id, code_hash, attempts FROM otp_codes
			WHERE phone = $1 AND purpose = 'login' AND used_at IS NULL AND expires_at > now()
			ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, phone).Scan(&id, &hash, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			failReason = "otp_missing"
			return ErrOTPInvalid
		}
		if err != nil {
			return err
		}
		if attempts >= otpMaxAttempts {
			failReason = "otp_exhausted"
			return ErrOTPExhausted
		}
		if subtle.ConstantTimeCompare([]byte(hash), []byte(s.otpHash(phone, code))) != 1 {
			// Catat percobaan salah di transaksi yang sama (baris ini sedang dikunci FOR UPDATE), lalu commit.
			// Dulu memakai s.pool di luar tx → menunggu kunci miliknya sendiri sampai timeout 30 detik.
			failReason = "otp_wrong"
			_, err := tx.Exec(ctx, `UPDATE otp_codes SET attempts = attempts + 1 WHERE id = $1`, id)
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE otp_codes SET used_at = now() WHERE id = $1`, id); err != nil {
			return err
		}
		userID, created, err := findOrCreateUser(ctx, tx, identity{provider: "sms", uid: phone, phone: phone, lang: lang})
		if err != nil {
			return err
		}
		if ok, err := adminAllowed(ctx, tx, userID, audience); err != nil || !ok {
			notAdmin, failReason = !ok, "not_admin"
			return err // kode tetap terpakai (commit), tapi tidak ada sesi admin
		}
		pair, err = s.issueSession(ctx, tx, userID, audience, created, c)
		return err
	})
	if err == nil && failReason == "otp_wrong" {
		err = ErrOTPInvalid
	}
	if err == nil && notAdmin {
		err = ErrNotAdmin
	}
	s.recordAttempt(ctx, phone, c, err == nil, failReason)
	return pair, err
}

func (s *Service) otpHash(phone, code string) string {
	return sha256Hex("otp", phone, code, string(s.secret))
}
