package main

import (
	"database/sql"
	"errors"
	"fmt"
)

// migrateStoredCredentialCiphertexts upgrades PR #50 credentials that were
// derived from JWT_SECRET to the dedicated MERIDIAN_SECRET_KEY. It never
// returns or logs plaintext credentials.
func migrateStoredCredentialCiphertexts(db *DB) error {
	if db == nil || !meridianSecretKeyConfigured {
		return nil
	}
	var panelCipher string
	if err := db.db.QueryRow("SELECT acme_token_ciphertext FROM panel_settings WHERE id=1").Scan(&panelCipher); err != nil {
		return fmt.Errorf("read panel credential ciphertext: %w", err)
	}
	if panelCipher != "" {
		if _, err := decryptPanelACMETokenWithSecret(panelCipher, meridianSecretKey); err != nil {
			plain, legacyErr := decryptPanelACMETokenWithSecret(panelCipher, jwtSecret)
			if legacyErr != nil {
				return fmt.Errorf("decrypt legacy panel credential: %w", legacyErr)
			}
			ciphertext, encErr := encryptPanelACMETokenWithSecret(plain, meridianSecretKey)
			if encErr != nil {
				return fmt.Errorf("re-encrypt panel credential: %w", encErr)
			}
			if _, err := db.db.Exec("UPDATE panel_settings SET acme_token_ciphertext=? WHERE id=1", ciphertext); err != nil {
				return fmt.Errorf("store migrated panel credential: %w", err)
			}
		}
	}

	var telegramCipher string
	if err := db.db.QueryRow("SELECT bot_token_ciphertext FROM telegram_report_settings WHERE id=1").Scan(&telegramCipher); err != nil {
		return fmt.Errorf("read Telegram credential ciphertext: %w", err)
	}
	if telegramCipher != "" {
		if _, err := decryptTelegramBotTokenWithSecret(telegramCipher, meridianSecretKey); err != nil {
			plain, legacyErr := decryptTelegramBotTokenWithSecret(telegramCipher, jwtSecret)
			if legacyErr != nil {
				return fmt.Errorf("decrypt legacy Telegram credential: %w", legacyErr)
			}
			ciphertext, encErr := encryptTelegramBotTokenWithSecret(plain, meridianSecretKey)
			if encErr != nil {
				return fmt.Errorf("re-encrypt Telegram credential: %w", encErr)
			}
			if _, err := db.db.Exec("UPDATE telegram_report_settings SET bot_token_ciphertext=? WHERE id=1", ciphertext); err != nil {
				return fmt.Errorf("store migrated Telegram credential: %w", err)
			}
		}
	}

	if hasEdgeCF, err := backupSQLiteColumnExists(db.db, "edge_tls_settings", "cf_token_ciphertext"); err == nil && hasEdgeCF {
		var edgeCFCipher string
		if err := db.db.QueryRow("SELECT cf_token_ciphertext FROM edge_tls_settings WHERE id=1").Scan(&edgeCFCipher); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read edge TLS Cloudflare token ciphertext: %w", err)
		}
		if edgeCFCipher != "" {
			if _, err := decryptPanelACMETokenWithSecret(edgeCFCipher, meridianSecretKey); err != nil {
				plain, legacyErr := decryptPanelACMETokenWithSecret(edgeCFCipher, jwtSecret)
				if legacyErr != nil {
					return fmt.Errorf("decrypt legacy edge TLS Cloudflare token: %w", legacyErr)
				}
				ciphertext, encErr := encryptPanelACMETokenWithSecret(plain, meridianSecretKey)
				if encErr != nil {
					return fmt.Errorf("re-encrypt edge TLS Cloudflare token: %w", encErr)
				}
				if _, err := db.db.Exec("UPDATE edge_tls_settings SET cf_token_ciphertext=? WHERE id=1", ciphertext); err != nil {
					return fmt.Errorf("store migrated edge TLS Cloudflare token: %w", err)
				}
			}
		}
	}

	migrateSiteSecretColumn := func(table, column, keyExpr, querySQL, updateSQL string) error {
		hasCol, err := backupSQLiteColumnExists(db.db, table, column)
		if err != nil || !hasCol {
			return err
		}
		rows, err := db.db.Query(querySQL)
		if err != nil {
			return err
		}
		type item struct {
			key    string
			cipher string
		}
		var updates []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.key, &it.cipher); err != nil {
				rows.Close()
				return err
			}
			if it.cipher == "" {
				continue
			}
			if _, err := decryptSiteAccountSecretWithSecrets(it.cipher, [][]byte{meridianSecretKey}); err == nil {
				continue
			}
			plain, legacyErr := decryptSiteAccountSecretWithSecrets(it.cipher, [][]byte{jwtSecret})
			if legacyErr != nil {
				rows.Close()
				return fmt.Errorf("decrypt legacy %s.%s (%s=%s): %w", table, column, keyExpr, it.key, legacyErr)
			}
			reenc, encErr := encryptSiteAccountSecretWithSecret(plain, meridianSecretKey)
			if encErr != nil {
				rows.Close()
				return fmt.Errorf("re-encrypt %s.%s (%s=%s): %w", table, column, keyExpr, it.key, encErr)
			}
			updates = append(updates, item{key: it.key, cipher: reenc})
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, it := range updates {
			if _, err := db.db.Exec(updateSQL, it.cipher, it.key); err != nil {
				return fmt.Errorf("store migrated %s.%s (%s=%s): %w", table, column, keyExpr, it.key, err)
			}
		}
		return nil
	}

	if err := migrateSiteSecretColumn("site_accounts", "password_ciphertext", "id",
		`SELECT CAST(id AS TEXT), password_ciphertext FROM site_accounts WHERE password_ciphertext<>''`,
		`UPDATE site_accounts SET password_ciphertext=? WHERE CAST(id AS TEXT)=?`); err != nil {
		return err
	}
	if err := migrateSiteSecretColumn("site_accounts", "security_password_ciphertext", "id",
		`SELECT CAST(id AS TEXT), security_password_ciphertext FROM site_accounts WHERE security_password_ciphertext<>''`,
		`UPDATE site_accounts SET security_password_ciphertext=? WHERE CAST(id AS TEXT)=?`); err != nil {
		return err
	}
	if err := migrateSiteSecretColumn("share_users", "password_ciphertext", "id",
		`SELECT CAST(id AS TEXT), password_ciphertext FROM share_users WHERE password_ciphertext<>''`,
		`UPDATE share_users SET password_ciphertext=? WHERE CAST(id AS TEXT)=?`); err != nil {
		return err
	}
	if err := migrateSiteSecretColumn("share_user_sessions", "token_ciphertext", "token_hash",
		`SELECT token_hash, token_ciphertext FROM share_user_sessions WHERE token_ciphertext<>''`,
		`UPDATE share_user_sessions SET token_ciphertext=? WHERE token_hash=?`); err != nil {
		return err
	}
	if err := migrateSiteSecretColumn("share_user_sessions", "upstream_token_ciphertext", "token_hash",
		`SELECT token_hash, upstream_token_ciphertext FROM share_user_sessions WHERE upstream_token_ciphertext<>''`,
		`UPDATE share_user_sessions SET upstream_token_ciphertext=? WHERE token_hash=?`); err != nil {
		return err
	}
	if err := migrateSiteSecretColumn("share_user_sessions", "edge_order_attempt", "token_hash",
		`SELECT token_hash, COALESCE(json_extract(edge_order_attempt, '$.cleanup'), '') FROM share_user_sessions WHERE edge_order_attempt<>''`,
		`UPDATE share_user_sessions SET edge_order_attempt=json_set(edge_order_attempt, '$.cleanup', ?) WHERE token_hash=?`); err != nil {
		return err
	}
	if err := migrateSiteSecretColumn("edge_nodes", "token_ciphertext", "id",
		`SELECT CAST(id AS TEXT), token_ciphertext FROM edge_nodes WHERE token_ciphertext<>''`,
		`UPDATE edge_nodes SET token_ciphertext=? WHERE CAST(id AS TEXT)=?`); err != nil {
		return err
	}
	if err := migrateSiteSecretColumn("admin_totp", "secret_ciphertext", "user_id",
		`SELECT CAST(user_id AS TEXT), secret_ciphertext FROM admin_totp WHERE secret_ciphertext<>''`,
		`UPDATE admin_totp SET secret_ciphertext=? WHERE CAST(user_id AS TEXT)=?`); err != nil {
		return err
	}
	if err := migrateSiteSecretColumn("admin_totp", "pending_secret_ciphertext", "user_id",
		`SELECT CAST(user_id AS TEXT), pending_secret_ciphertext FROM admin_totp WHERE pending_secret_ciphertext<>''`,
		`UPDATE admin_totp SET pending_secret_ciphertext=? WHERE CAST(user_id AS TEXT)=?`); err != nil {
		return err
	}
	return nil
}
