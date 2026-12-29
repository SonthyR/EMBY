package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6238 TOTP requires HMAC-SHA1 for universal Authenticator app compatibility.
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	totpPeriodSeconds    = 30
	totpDigits           = 6
	totpIssuer           = "Yundu"
	totpRecoveryCount    = 8
	totpRecoveryAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	mfaChallengeTTL      = 5 * time.Minute
	mfaUsedJTICap        = 2048
)

var (
	errTOTPNotEnabled     = errors.New("两步验证尚未开启")
	errTOTPNoPending      = errors.New("尚未生成两步验证绑定密钥，请重新点击开启")
	errTOTPInvalidCode    = errors.New("动态验证码或恢复码错误")
	errTOTPRecoveryNeeded = errors.New("请输入 6 位动态验证码或一次性恢复码")
	errMFAChallengeFailed = errors.New("二次验证会话已失效，请重新输入账号密码")
	errTOTPAlreadyEnabled = errors.New("两步验证已开启")
)

var totpBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

type AdminTOTPStatus struct {
	Enabled                bool   `json:"enabled"`
	EnabledAt              string `json:"enabled_at"`
	RecoveryCodesRemaining int    `json:"recovery_codes_remaining"`
}

func generateTOTPSecret() (string, error) {
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return totpBase32.EncodeToString(raw), nil
}

func computeTOTPCode(secretBase32 string, step int64) (string, error) {
	normalized := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secretBase32), " ", ""))
	key, err := totpBase32.DecodeString(normalized)
	if err != nil {
		return "", err
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(step)) // #nosec G115 -- Unix time / 30 is non-negative.
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (int(sum[offset]&0x7f) << 24) |
		(int(sum[offset+1]&0xff) << 16) |
		(int(sum[offset+2]&0xff) << 8) |
		int(sum[offset+3]&0xff)
	code %= 1_000_000
	return fmt.Sprintf("%06d", code), nil
}

func normalizeTOTPCode(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	return s
}

func isSixDigitCode(s string) bool {
	if len(s) != totpDigits {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func verifyTOTPCode(secretBase32, rawCode string, now time.Time, lastUsedStep int64) (int64, bool) {
	code := normalizeTOTPCode(rawCode)
	if !isSixDigitCode(code) {
		return 0, false
	}
	currentStep := now.Unix() / totpPeriodSeconds
	for _, offset := range []int64{-1, 0, 1} {
		step := currentStep + offset
		if step <= lastUsedStep {
			continue
		}
		expected, err := computeTOTPCode(secretBase32, step)
		if err != nil {
			return 0, false
		}
		if subtle.ConstantTimeCompare([]byte(expected), []byte(code)) == 1 {
			return step, true
		}
	}
	return 0, false
}

func buildTOTPAuthURI(issuer, account, secretBase32 string) string {
	label := url.PathEscape(issuer) + ":" + url.PathEscape(account)
	q := url.Values{}
	q.Set("secret", secretBase32)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", "6")
	q.Set("period", "30")
	return "otpauth://totp/" + label + "?" + q.Encode()
}

func normalizeRecoveryCode(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	return s
}

func hashRecoveryCodeWithSalt(salt []byte, normalized string) string {
	h := sha256.New()
	h.Write(salt)
	h.Write([]byte(normalized))
	return "s1:" + hex.EncodeToString(salt) + ":" + hex.EncodeToString(h.Sum(nil))
}

func generateRecoveryCodes(count int) ([]string, []string, error) {
	if count <= 0 {
		count = totpRecoveryCount
	}
	plain := make([]string, 0, count)
	hashed := make([]string, 0, count)
	alphaLen := big.NewInt(int64(len(totpRecoveryAlphabet)))
	for i := 0; i < count; i++ {
		var raw [8]byte
		for j := 0; j < 8; j++ {
			n, err := rand.Int(rand.Reader, alphaLen)
			if err != nil {
				return nil, nil, err
			}
			raw[j] = totpRecoveryAlphabet[n.Int64()]
		}
		code := string(raw[:4]) + "-" + string(raw[4:])
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return nil, nil, err
		}
		plain = append(plain, code)
		hashed = append(hashed, hashRecoveryCodeWithSalt(salt, string(raw[:])))
	}
	return plain, hashed, nil
}

func matchAndRemoveRecoveryCode(hashes []string, rawInput string) ([]string, bool) {
	normalized := normalizeRecoveryCode(rawInput)
	if len(normalized) != 8 {
		return hashes, false
	}
	matchIdx := -1
	for i, stored := range hashes {
		parts := strings.Split(stored, ":")
		if len(parts) != 3 || parts[0] != "s1" {
			continue
		}
		salt, err := hex.DecodeString(parts[1])
		if err != nil || len(salt) < 8 {
			continue
		}
		expectedHex := parts[2]
		got := hashRecoveryCodeWithSalt(salt, normalized)
		gotParts := strings.Split(got, ":")
		if len(gotParts) == 3 && subtle.ConstantTimeCompare([]byte(expectedHex), []byte(gotParts[2])) == 1 {
			if matchIdx < 0 {
				matchIdx = i
			}
		}
	}
	if matchIdx < 0 {
		return hashes, false
	}
	remaining := make([]string, 0, len(hashes)-1)
	remaining = append(remaining, hashes[:matchIdx]...)
	remaining = append(remaining, hashes[matchIdx+1:]...)
	return remaining, true
}

func parseRecoveryHashes(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func (d *DB) AdminTOTPStatus(userID int64) (AdminTOTPStatus, error) {
	var enabled int
	var enabledAt, hashesJSON string
	err := d.db.QueryRow(`
		SELECT enabled, enabled_at, recovery_hashes_json
		FROM admin_totp
		WHERE user_id=?`, userID).Scan(&enabled, &enabledAt, &hashesJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return AdminTOTPStatus{}, nil
	}
	if err != nil {
		return AdminTOTPStatus{}, err
	}
	return AdminTOTPStatus{
		Enabled:                enabled != 0,
		EnabledAt:              enabledAt,
		RecoveryCodesRemaining: len(parseRecoveryHashes(hashesJSON)),
	}, nil
}

func (d *DB) AdminTOTPEnabled(userID int64) (bool, error) {
	var enabled int
	err := d.db.QueryRow(`SELECT enabled FROM admin_totp WHERE user_id=?`, userID).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return enabled != 0, nil
}

func (d *DB) SaveAdminTOTPPending(userID int64, secretBase32 string) error {
	cipher, err := encryptSiteAccountSecret(secretBase32)
	if err != nil {
		return err
	}
	var enabled int
	err = d.db.QueryRow(`SELECT enabled FROM admin_totp WHERE user_id=?`, userID).Scan(&enabled)
	if err == nil && enabled != 0 {
		return errTOTPAlreadyEnabled
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = d.db.Exec(`
		INSERT INTO admin_totp (user_id, enabled, secret_ciphertext, pending_secret_ciphertext, recovery_hashes_json, last_used_step, enabled_at, updated_at)
		VALUES (?, 0, '', ?, '[]', 0, '', CURRENT_TIMESTAMP)
		ON CONFLICT(user_id) DO UPDATE SET
			pending_secret_ciphertext=excluded.pending_secret_ciphertext,
			updated_at=CURRENT_TIMESTAMP
		WHERE admin_totp.enabled=0`, userID, cipher)
	return err
}

func (d *DB) EnableAdminTOTP(userID int64, code string, now time.Time) ([]string, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var enabled int
	var pendingCipher string
	err = tx.QueryRow(`SELECT enabled, pending_secret_ciphertext FROM admin_totp WHERE user_id=?`, userID).Scan(&enabled, &pendingCipher)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errTOTPNoPending
	}
	if err != nil {
		return nil, err
	}
	if enabled != 0 {
		return nil, errTOTPAlreadyEnabled
	}
	if pendingCipher == "" {
		return nil, errTOTPNoPending
	}
	secret, err := decryptSiteAccountSecretWithSecrets(pendingCipher, storedCredentialSecrets())
	if err != nil {
		return nil, fmt.Errorf("无法解密待绑定密钥: %w", err)
	}
	step, ok := verifyTOTPCode(secret, code, now, 0)
	if !ok {
		return nil, errTOTPInvalidCode
	}
	activeCipher, err := encryptSiteAccountSecret(secret)
	if err != nil {
		return nil, err
	}
	plainCodes, hashedCodes, err := generateRecoveryCodes(totpRecoveryCount)
	if err != nil {
		return nil, err
	}
	hashesJSON, err := json.Marshal(hashedCodes)
	if err != nil {
		return nil, err
	}
	enabledAt := now.UTC().Format(time.RFC3339)
	if _, err := tx.Exec(`
		UPDATE admin_totp
		SET enabled=1, secret_ciphertext=?, pending_secret_ciphertext='', recovery_hashes_json=?,
		    last_used_step=?, enabled_at=?, updated_at=CURRENT_TIMESTAMP
		WHERE user_id=?`, activeCipher, string(hashesJSON), step, enabledAt, userID); err != nil {
		return nil, err
	}
	epoch, err := d.BumpSessionEpochTx(tx)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	setSessionGeneration(epoch)
	return plainCodes, nil
}

func (d *DB) VerifyAdminTOTPLogin(userID int64, code, recoveryCode string, now time.Time) (bool, int, error) {
	code = strings.TrimSpace(code)
	recoveryCode = strings.TrimSpace(recoveryCode)
	if code == "" && recoveryCode == "" {
		return false, 0, errTOTPRecoveryNeeded
	}
	tx, err := d.db.Begin()
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()

	var enabled int
	var secretCipher, hashesJSON string
	var lastUsedStep int64
	err = tx.QueryRow(`
		SELECT enabled, secret_ciphertext, recovery_hashes_json, last_used_step
		FROM admin_totp
		WHERE user_id=?`, userID).Scan(&enabled, &secretCipher, &hashesJSON, &lastUsedStep)
	if errors.Is(err, sql.ErrNoRows) || enabled == 0 {
		return false, 0, errTOTPNotEnabled
	}
	if err != nil {
		return false, 0, err
	}
	hashes := parseRecoveryHashes(hashesJSON)

	if code != "" {
		secret, err := decryptSiteAccountSecretWithSecrets(secretCipher, storedCredentialSecrets())
		if err != nil {
			return false, 0, fmt.Errorf("无法解密两步验证密钥: %w", err)
		}
		step, ok := verifyTOTPCode(secret, code, now, lastUsedStep)
		if !ok {
			return false, 0, errTOTPInvalidCode
		}
		if _, err := tx.Exec(`UPDATE admin_totp SET last_used_step=?, updated_at=CURRENT_TIMESTAMP WHERE user_id=?`, step, userID); err != nil {
			return false, 0, err
		}
		if err := tx.Commit(); err != nil {
			return false, 0, err
		}
		return false, len(hashes), nil
	}

	remaining, ok := matchAndRemoveRecoveryCode(hashes, recoveryCode)
	if !ok {
		return false, 0, errTOTPInvalidCode
	}
	remainingJSON, err := json.Marshal(remaining)
	if err != nil {
		return false, 0, err
	}
	if _, err := tx.Exec(`UPDATE admin_totp SET recovery_hashes_json=?, updated_at=CURRENT_TIMESTAMP WHERE user_id=?`, string(remainingJSON), userID); err != nil {
		return false, 0, err
	}
	if err := tx.Commit(); err != nil {
		return false, 0, err
	}
	return true, len(remaining), nil
}

func (d *DB) RegenerateAdminRecoveryCodes(userID int64, code string, now time.Time) ([]string, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var enabled int
	var secretCipher string
	var lastUsedStep int64
	err = tx.QueryRow(`SELECT enabled, secret_ciphertext, last_used_step FROM admin_totp WHERE user_id=?`, userID).Scan(&enabled, &secretCipher, &lastUsedStep)
	if errors.Is(err, sql.ErrNoRows) || enabled == 0 {
		return nil, errTOTPNotEnabled
	}
	if err != nil {
		return nil, err
	}
	secret, err := decryptSiteAccountSecretWithSecrets(secretCipher, storedCredentialSecrets())
	if err != nil {
		return nil, fmt.Errorf("无法解密两步验证密钥: %w", err)
	}
	step, ok := verifyTOTPCode(secret, code, now, lastUsedStep)
	if !ok {
		return nil, errTOTPInvalidCode
	}
	plainCodes, hashedCodes, err := generateRecoveryCodes(totpRecoveryCount)
	if err != nil {
		return nil, err
	}
	hashesJSON, err := json.Marshal(hashedCodes)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE admin_totp SET recovery_hashes_json=?, last_used_step=?, updated_at=CURRENT_TIMESTAMP WHERE user_id=?`, string(hashesJSON), step, userID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return plainCodes, nil
}

func (d *DB) DisableAdminTOTP(userID int64, code, recoveryCode string, now time.Time) (bool, error) {
	code = strings.TrimSpace(code)
	recoveryCode = strings.TrimSpace(recoveryCode)
	if code == "" && recoveryCode == "" {
		return false, errTOTPRecoveryNeeded
	}
	tx, err := d.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var enabled int
	var secretCipher, hashesJSON string
	var lastUsedStep int64
	err = tx.QueryRow(`
		SELECT enabled, secret_ciphertext, recovery_hashes_json, last_used_step
		FROM admin_totp
		WHERE user_id=?`, userID).Scan(&enabled, &secretCipher, &hashesJSON, &lastUsedStep)
	if errors.Is(err, sql.ErrNoRows) || enabled == 0 {
		return false, errTOTPNotEnabled
	}
	if err != nil {
		return false, err
	}
	usedRecovery := false
	if code != "" {
		secret, err := decryptSiteAccountSecretWithSecrets(secretCipher, storedCredentialSecrets())
		if err != nil {
			return false, fmt.Errorf("无法解密两步验证密钥: %w", err)
		}
		if _, ok := verifyTOTPCode(secret, code, now, lastUsedStep); !ok {
			return false, errTOTPInvalidCode
		}
	} else {
		hashes := parseRecoveryHashes(hashesJSON)
		if _, ok := matchAndRemoveRecoveryCode(hashes, recoveryCode); !ok {
			return false, errTOTPInvalidCode
		}
		usedRecovery = true
	}
	if _, err := tx.Exec(`DELETE FROM admin_totp WHERE user_id=?`, userID); err != nil {
		return false, err
	}
	epoch, err := d.BumpSessionEpochTx(tx)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	setSessionGeneration(epoch)
	return usedRecovery, nil
}

func (d *DB) ResetAdminTOTPByCLI() error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return err
	}
	switch {
	case count == 0:
		return errAdminNotConfigured
	case count != 1:
		return errMultipleAdmins
	}
	if _, err := tx.Exec(`DELETE FROM admin_totp`); err != nil {
		return err
	}
	epoch, err := d.BumpSessionEpochTx(tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	setSessionGeneration(epoch)
	return nil
}

// reencryptAdminTOTPSecrets migrates admin_totp ciphertexts during backup restore.
func reencryptAdminTOTPSecrets(tx *sql.Tx, oldSecrets [][]byte, newCredentialKey []byte) error {
	hasSecret, err := backupSQLiteColumnExists(tx, "admin_totp", "secret_ciphertext")
	if err != nil || !hasSecret {
		return err
	}
	hasPending, err := backupSQLiteColumnExists(tx, "admin_totp", "pending_secret_ciphertext")
	if err != nil || !hasPending {
		return err
	}
	allDecryptSecrets := append([][]byte(nil), oldSecrets...)
	allDecryptSecrets = append(allDecryptSecrets, newCredentialKey)

	rows, err := tx.Query(`SELECT user_id, secret_ciphertext, pending_secret_ciphertext FROM admin_totp WHERE secret_ciphertext<>'' OR pending_secret_ciphertext<>''`)
	if err != nil {
		return err
	}
	type totpRow struct {
		userID  int64
		secret  string
		pending string
	}
	var updates []totpRow
	for rows.Next() {
		var item totpRow
		if err := rows.Scan(&item.userID, &item.secret, &item.pending); err != nil {
			rows.Close()
			return err
		}
		if item.secret != "" {
			plain, decErr := decryptSiteAccountSecretWithSecrets(item.secret, allDecryptSecrets)
			if decErr != nil {
				rows.Close()
				return fmt.Errorf("无法解密管理员两步验证密钥: %w", decErr)
			}
			item.secret, err = encryptSiteAccountSecretWithSecret(plain, newCredentialKey)
			if err != nil {
				rows.Close()
				return fmt.Errorf("无法迁移管理员两步验证密钥: %w", err)
			}
		}
		if item.pending != "" {
			plain, decErr := decryptSiteAccountSecretWithSecrets(item.pending, allDecryptSecrets)
			if decErr != nil {
				rows.Close()
				return fmt.Errorf("无法解密管理员待绑定两步验证密钥: %w", decErr)
			}
			item.pending, err = encryptSiteAccountSecretWithSecret(plain, newCredentialKey)
			if err != nil {
				rows.Close()
				return fmt.Errorf("无法迁移管理员待绑定两步验证密钥: %w", err)
			}
		}
		updates = append(updates, item)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range updates {
		if _, err := tx.Exec(`UPDATE admin_totp SET secret_ciphertext=?, pending_secret_ciphertext=? WHERE user_id=?`, item.secret, item.pending, item.userID); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Short-lived signed MFA challenge tokens

func mfaChallengeSigningKey() []byte {
	h := hmac.New(sha256.New, jwtSecret)
	h.Write([]byte("yundu-admin-mfa:v1"))
	return h.Sum(nil)
}

func generateMFAChallengeToken(userID int64, username, clientIP string) (string, error) {
	jtiRaw := make([]byte, 16)
	if _, err := rand.Read(jtiRaw); err != nil {
		return "", err
	}
	header := jwtHeaderEncoded
	payload, err := json.Marshal(struct {
		Sub     int64  `json:"sub"`
		Name    string `json:"name"`
		Purpose string `json:"purpose"`
		IP      string `json:"ip"`
		JTI     string `json:"jti"`
		Exp     int64  `json:"exp"`
		Ver     uint64 `json:"ver"`
	}{
		Sub:     userID,
		Name:    username,
		Purpose: "admin_mfa",
		IP:      clientIP,
		JTI:     hex.EncodeToString(jtiRaw),
		Exp:     time.Now().Add(mfaChallengeTTL).Unix(),
		Ver:     sessionGeneration.Load(),
	})
	if err != nil {
		return "", err
	}
	payloadEnc := base64url(payload)
	sig := hmacSHA256(header+"."+payloadEnc, mfaChallengeSigningKey())
	return header + "." + payloadEnc + "." + sig, nil
}

func validateMFAChallengeToken(token, clientIP string) (int64, string, string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != jwtHeaderEncoded {
		return 0, "", "", errMFAChallengeFailed
	}
	expectedSig := hmacSHA256(parts[0]+"."+parts[1], mfaChallengeSigningKey())
	if !hmac.Equal([]byte(parts[2]), []byte(expectedSig)) {
		return 0, "", "", errMFAChallengeFailed
	}
	payload, err := base64urlDecode(parts[1])
	if err != nil {
		return 0, "", "", errMFAChallengeFailed
	}
	var claims struct {
		Sub     int64  `json:"sub"`
		Name    string `json:"name"`
		Purpose string `json:"purpose"`
		IP      string `json:"ip"`
		JTI     string `json:"jti"`
		Exp     int64  `json:"exp"`
		Ver     uint64 `json:"ver"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return 0, "", "", errMFAChallengeFailed
	}
	if claims.Purpose != "admin_mfa" || claims.JTI == "" || claims.Sub <= 0 || claims.Name == "" {
		return 0, "", "", errMFAChallengeFailed
	}
	if time.Now().Unix() > claims.Exp {
		return 0, "", "", errMFAChallengeFailed
	}
	if claims.Ver == 0 || claims.Ver != sessionGeneration.Load() {
		return 0, "", "", errMFAChallengeFailed
	}
	if subtle.ConstantTimeCompare([]byte(claims.IP), []byte(clientIP)) != 1 {
		return 0, "", "", errMFAChallengeFailed
	}
	return claims.Sub, claims.Name, claims.JTI, nil
}

func (a *App) isMFAJTIConsumed(jti string, now time.Time) bool {
	a.mfaUsedMu.Lock()
	defer a.mfaUsedMu.Unlock()
	for k, exp := range a.mfaUsedJTI {
		if now.After(exp) {
			delete(a.mfaUsedJTI, k)
		}
	}
	_, used := a.mfaUsedJTI[jti]
	return used
}

func (a *App) consumeMFAJTI(jti string, now time.Time) bool {
	a.mfaUsedMu.Lock()
	defer a.mfaUsedMu.Unlock()
	if a.mfaUsedJTI == nil {
		a.mfaUsedJTI = make(map[string]time.Time)
	}
	for k, exp := range a.mfaUsedJTI {
		if now.After(exp) {
			delete(a.mfaUsedJTI, k)
		}
	}
	if _, used := a.mfaUsedJTI[jti]; used {
		return false
	}
	if len(a.mfaUsedJTI) >= mfaUsedJTICap {
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range a.mfaUsedJTI {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey != "" {
			delete(a.mfaUsedJTI, oldestKey)
		}
	}
	a.mfaUsedJTI[jti] = now.Add(mfaChallengeTTL)
	return true
}

// ---------------------------------------------------------------------------
// HTTP Handlers

// POST /api/auth/login/2fa
func (a *App) handleLogin2FA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	client := requestClientKey(r, a.trustedProxies)
	now := time.Now()
	if allowed, retryAfter := a.limiter().allow(client, now); !allowed {
		a.authRateLimitErr(w, "too many login attempts; try again later", retryAfter)
		return
	}
	var req struct {
		MFAToken     string `json:"mfa_token"`
		Code         string `json:"code"`
		RecoveryCode string `json:"recovery_code"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	userID, username, jti, err := validateMFAChallengeToken(strings.TrimSpace(req.MFAToken), client)
	if err != nil || a.isMFAJTIConsumed(jti, now) {
		blocked, retryAfter := a.limiter().recordFailure(client, now)
		a.recordAdminAudit(r, username, "auth", "admin_login_failed", username, "二次验证令牌无效或已过期", "failed", loginFailedNotifyLevel(blocked))
		if blocked {
			a.authRateLimitErr(w, "too many login attempts; try again later", retryAfter)
			return
		}
		a.jsonErr(w, http.StatusUnauthorized, errMFAChallengeFailed.Error())
		return
	}
	account, err := a.db.AdminAccountByID(userID)
	if err != nil || account.Username != username {
		a.jsonErr(w, http.StatusUnauthorized, errMFAChallengeFailed.Error())
		return
	}
	usedRecovery, remaining, err := a.db.VerifyAdminTOTPLogin(userID, req.Code, req.RecoveryCode, now)
	if err != nil {
		blocked, retryAfter := a.limiter().recordFailure(client, now)
		detail := "两步验证失败"
		if strings.TrimSpace(req.Code) == "" && strings.TrimSpace(req.RecoveryCode) != "" {
			detail = "恢复码校验失败"
		}
		a.recordAdminAudit(r, username, "auth", "admin_login_failed", username, detail, "failed", loginFailedNotifyLevel(blocked))
		if blocked {
			a.authRateLimitErr(w, "too many login attempts; try again later", retryAfter)
			return
		}
		if errors.Is(err, errTOTPInvalidCode) || errors.Is(err, errTOTPRecoveryNeeded) {
			a.jsonErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		a.jsonErr(w, http.StatusInternalServerError, "two-factor verification unavailable")
		return
	}
	if !a.consumeMFAJTI(jti, now) {
		a.jsonErr(w, http.StatusUnauthorized, errMFAChallengeFailed.Error())
		return
	}
	a.limiter().reset(client)
	token, err := generateToken(userID, username)
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if usedRecovery {
		a.recordAdminAudit(r, username, "auth", "admin_login", username, fmt.Sprintf("使用一次性恢复码登录（剩余 %d 个）", remaining), "warning", "recovery")
	} else {
		a.recordAdminAudit(r, username, "auth", "admin_login", username, "管理员登录成功（2FA 已验证）", "success", "login")
	}
	a.setSessionCookie(w, r, token)
	a.jsonOK(w, map[string]interface{}{
		"username":                 username,
		"used_recovery_code":       usedRecovery,
		"recovery_codes_remaining": remaining,
	})
}

func loginFailedNotifyLevel(lockedOut bool) string {
	if lockedOut {
		return "recovery"
	}
	return "login_failed"
}

// GET /api/account/totp
func (a *App) handleAccountTOTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	userID, _, err := a.authenticatedSession(r)
	if err != nil {
		a.jsonErr(w, http.StatusUnauthorized, "session expired or invalid")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	status, err := a.db.AdminTOTPStatus(userID)
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "failed to load two-factor status")
		return
	}
	a.jsonOK(w, status)
}

// POST /api/account/totp/setup
func (a *App) handleAccountTOTPSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	userID, username, err := a.authenticatedSession(r)
	if err != nil {
		a.jsonErr(w, http.StatusUnauthorized, "session expired or invalid")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !storedCredentialSecretStable() {
		a.jsonErr(w, http.StatusConflict, "当前未使用持久密钥（JWT_SECRET / MERIDIAN_SECRET_KEY），重启后无法解密两步验证密钥，请先配置稳定密钥")
		return
	}
	credKey := "cred|" + requestClientKey(r, a.trustedProxies)
	now := time.Now()
	if allowed, retryAfter := a.limiter().allow(credKey, now); !allowed {
		a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"` // #nosec G117 -- request-only credential DTO.
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.CurrentPassword == "" || len(req.CurrentPassword) > 72 {
		blocked, retryAfter := a.limiter().recordFailure(credKey, now)
		a.recordAdminAudit(r, username, "security", "admin_totp_setup_failed", username, "当前密码校验失败", "failed", loginFailedNotifyLevel(blocked))
		if blocked {
			a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
			return
		}
		a.jsonErr(w, http.StatusForbidden, "当前密码不正确")
		return
	}
	if verifiedID, err := a.db.VerifyUser(username, req.CurrentPassword); err != nil || verifiedID != userID {
		blocked, retryAfter := a.limiter().recordFailure(credKey, now)
		a.recordAdminAudit(r, username, "security", "admin_totp_setup_failed", username, "当前密码校验失败", "failed", loginFailedNotifyLevel(blocked))
		if blocked {
			a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
			return
		}
		a.jsonErr(w, http.StatusForbidden, "当前密码不正确")
		return
	}
	a.limiter().reset(credKey)
	secret, err := generateTOTPSecret()
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "无法生成两步验证密钥")
		return
	}
	otpAuthURI := buildTOTPAuthURI(totpIssuer, username, secret)
	qrDataURI, err := encodeQRSVGDataURI(otpAuthURI)
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "无法生成二维码")
		return
	}
	if err := a.db.SaveAdminTOTPPending(userID, secret); err != nil {
		if errors.Is(err, errTOTPAlreadyEnabled) {
			a.jsonErr(w, http.StatusConflict, err.Error())
			return
		}
		a.jsonErr(w, http.StatusInternalServerError, "无法保存待绑定密钥")
		return
	}
	a.jsonOK(w, map[string]interface{}{
		"secret":          secret,
		"otpauth_uri":     otpAuthURI,
		"qr_svg_data_uri": qrDataURI,
		"issuer":          totpIssuer,
		"account":         username,
	})
}

// POST /api/account/totp/enable
func (a *App) handleAccountTOTPEnable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	userID, username, err := a.authenticatedSession(r)
	if err != nil {
		a.jsonErr(w, http.StatusUnauthorized, "session expired or invalid")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !storedCredentialSecretStable() {
		a.jsonErr(w, http.StatusConflict, "当前未使用持久密钥（JWT_SECRET / MERIDIAN_SECRET_KEY），重启后无法解密两步验证密钥，请先配置稳定密钥")
		return
	}
	credKey := "cred|" + requestClientKey(r, a.trustedProxies)
	now := time.Now()
	if allowed, retryAfter := a.limiter().allow(credKey, now); !allowed {
		a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	codes, err := a.db.EnableAdminTOTP(userID, req.Code, now)
	if err != nil {
		switch {
		case errors.Is(err, errTOTPInvalidCode):
			blocked, retryAfter := a.limiter().recordFailure(credKey, now)
			a.recordAdminAudit(r, username, "security", "admin_totp_enable_failed", username, "绑定动态验证码校验失败", "failed", loginFailedNotifyLevel(blocked))
			if blocked {
				a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
				return
			}
			a.jsonErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, errTOTPNoPending):
			a.jsonErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, errTOTPAlreadyEnabled):
			a.jsonErr(w, http.StatusConflict, err.Error())
		default:
			a.jsonErr(w, http.StatusInternalServerError, "开启两步验证失败")
		}
		return
	}
	a.limiter().reset(credKey)
	token, err := generateToken(userID, username)
	if err == nil {
		a.setSessionCookie(w, r, token)
	}
	a.recordAdminAudit(r, username, "security", "admin_totp_enabled", username, "管理员已开启 TOTP 两步验证", "success", "sensitive")
	a.jsonOK(w, map[string]interface{}{
		"enabled":        true,
		"recovery_codes": codes,
	})
}

// POST /api/account/totp/disable
func (a *App) handleAccountTOTPDisable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	userID, username, err := a.authenticatedSession(r)
	if err != nil {
		a.jsonErr(w, http.StatusUnauthorized, "session expired or invalid")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	credKey := "cred|" + requestClientKey(r, a.trustedProxies)
	now := time.Now()
	if allowed, retryAfter := a.limiter().allow(credKey, now); !allowed {
		a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"` // #nosec G117 -- request-only credential DTO.
		Code            string `json:"code"`
		RecoveryCode    string `json:"recovery_code"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.CurrentPassword == "" || len(req.CurrentPassword) > 72 {
		blocked, retryAfter := a.limiter().recordFailure(credKey, now)
		a.recordAdminAudit(r, username, "security", "admin_totp_disable_failed", username, "当前密码校验失败", "failed", loginFailedNotifyLevel(blocked))
		if blocked {
			a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
			return
		}
		a.jsonErr(w, http.StatusForbidden, "当前密码不正确")
		return
	}
	if verifiedID, err := a.db.VerifyUser(username, req.CurrentPassword); err != nil || verifiedID != userID {
		blocked, retryAfter := a.limiter().recordFailure(credKey, now)
		a.recordAdminAudit(r, username, "security", "admin_totp_disable_failed", username, "当前密码校验失败", "failed", loginFailedNotifyLevel(blocked))
		if blocked {
			a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
			return
		}
		a.jsonErr(w, http.StatusForbidden, "当前密码不正确")
		return
	}
	usedRecovery, err := a.db.DisableAdminTOTP(userID, req.Code, req.RecoveryCode, now)
	if err != nil {
		switch {
		case errors.Is(err, errTOTPInvalidCode), errors.Is(err, errTOTPRecoveryNeeded):
			blocked, retryAfter := a.limiter().recordFailure(credKey, now)
			a.recordAdminAudit(r, username, "security", "admin_totp_disable_failed", username, "动态验证码或恢复码校验失败", "failed", loginFailedNotifyLevel(blocked))
			if blocked {
				a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
				return
			}
			a.jsonErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, errTOTPNotEnabled):
			a.jsonErr(w, http.StatusBadRequest, err.Error())
		default:
			a.jsonErr(w, http.StatusInternalServerError, "关闭两步验证失败")
		}
		return
	}
	a.limiter().reset(credKey)
	token, err := generateToken(userID, username)
	if err == nil {
		a.setSessionCookie(w, r, token)
	}
	detail := "管理员已关闭 TOTP 两步验证"
	if usedRecovery {
		detail = "管理员使用一次性恢复码关闭了两步验证"
	}
	a.recordAdminAudit(r, username, "security", "admin_totp_disabled", username, detail, "warning", "sensitive")
	a.jsonOK(w, map[string]bool{"enabled": false})
}

// POST /api/account/totp/recovery-codes
func (a *App) handleAccountTOTPRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	userID, username, err := a.authenticatedSession(r)
	if err != nil {
		a.jsonErr(w, http.StatusUnauthorized, "session expired or invalid")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	credKey := "cred|" + requestClientKey(r, a.trustedProxies)
	now := time.Now()
	if allowed, retryAfter := a.limiter().allow(credKey, now); !allowed {
		a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"` // #nosec G117 -- request-only credential DTO.
		Code            string `json:"code"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.CurrentPassword == "" || len(req.CurrentPassword) > 72 {
		blocked, retryAfter := a.limiter().recordFailure(credKey, now)
		a.recordAdminAudit(r, username, "security", "admin_totp_recovery_failed", username, "当前密码校验失败", "failed", loginFailedNotifyLevel(blocked))
		if blocked {
			a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
			return
		}
		a.jsonErr(w, http.StatusForbidden, "当前密码不正确")
		return
	}
	if verifiedID, err := a.db.VerifyUser(username, req.CurrentPassword); err != nil || verifiedID != userID {
		blocked, retryAfter := a.limiter().recordFailure(credKey, now)
		a.recordAdminAudit(r, username, "security", "admin_totp_recovery_failed", username, "当前密码校验失败", "failed", loginFailedNotifyLevel(blocked))
		if blocked {
			a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
			return
		}
		a.jsonErr(w, http.StatusForbidden, "当前密码不正确")
		return
	}
	codes, err := a.db.RegenerateAdminRecoveryCodes(userID, req.Code, now)
	if err != nil {
		switch {
		case errors.Is(err, errTOTPInvalidCode):
			blocked, retryAfter := a.limiter().recordFailure(credKey, now)
			a.recordAdminAudit(r, username, "security", "admin_totp_recovery_failed", username, "动态验证码校验失败", "failed", loginFailedNotifyLevel(blocked))
			if blocked {
				a.authRateLimitErr(w, "too many verification attempts; try again later", retryAfter)
				return
			}
			a.jsonErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, errTOTPNotEnabled):
			a.jsonErr(w, http.StatusBadRequest, err.Error())
		default:
			a.jsonErr(w, http.StatusInternalServerError, "重新生成恢复码失败")
		}
		return
	}
	a.limiter().reset(credKey)
	a.recordAdminAudit(r, username, "security", "admin_totp_recovery_regenerated", username, "已重新生成 8 个一次性恢复码", "success", "sensitive")
	a.jsonOK(w, map[string]interface{}{"recovery_codes": codes})
}
