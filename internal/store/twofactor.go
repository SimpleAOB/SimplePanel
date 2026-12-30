package store

import (
	"context"
	"database/sql"
)

// TwoFactorSecret returns a user's authenticator secret: the active one,
// or the pending one while they are setting it up.
func (s *Store) TwoFactorSecret(ctx context.Context, userID int64) (string, error) {
	var sec string
	err := s.db.QueryRowContext(ctx, `SELECT totp_secret FROM users WHERE id=?`, userID).Scan(&sec)
	return sec, mapErr(err)
}

// SetPendingTwoFactor stores a secret to be confirmed with EnableTwoFactor.
// It never replaces an active one (ErrConflict).
func (s *Store) SetPendingTwoFactor(ctx context.Context, userID int64, secret string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET totp_secret=?, totp_last=0 WHERE id=? AND totp_on=0`, secret, userID)
	return changed(res, err)
}

// EnableTwoFactor turns on the pending secret and stores the backup codes.
// step is the time step of the code that confirmed it.
func (s *Store) EnableTwoFactor(ctx context.Context, userID int64, secret string, step int64, codes []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE users SET totp_on=1, totp_last=? WHERE id=? AND totp_on=0 AND totp_secret=? AND totp_secret<>''`, step, userID, secret)
	if err := changed(res, err); err != nil {
		return err
	}
	if err := replaceBackupCodes(ctx, tx, userID, codes); err != nil {
		return err
	}
	return tx.Commit()
}

// DisableTwoFactor turns two-factor sign-in off and forgets the secret and
// backup codes.
func (s *Store) DisableTwoFactor(ctx context.Context, userID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := disableTwoFactor(ctx, tx, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func disableTwoFactor(ctx context.Context, tx *sql.Tx, userID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE users SET totp_on=0, totp_secret='', totp_last=0 WHERE id=?`, userID); err != nil {
		return err
	}
	return replaceBackupCodes(ctx, tx, userID, nil)
}

// UseTwoFactorStep records that the code for step was used. It fails with
// ErrConflict if that code, or a later one, was used before.
func (s *Store) UseTwoFactorStep(ctx context.Context, userID, step int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET totp_last=? WHERE id=? AND totp_on=1 AND totp_last<?`, step, userID, step)
	return changed(res, err)
}

// UseBackupCode burns a backup code; ErrConflict if there is no such code.
func (s *Store) UseBackupCode(ctx context.Context, userID int64, code string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM backup_codes WHERE user_id=? AND code_hash=?`, userID, hashToken(code))
	return changed(res, err)
}

// ReplaceBackupCodes replaces all of a user's backup codes. Codes are
// passed cleaned (no dashes); only hashes are stored.
func (s *Store) ReplaceBackupCodes(ctx context.Context, userID int64, codes []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := replaceBackupCodes(ctx, tx, userID, codes); err != nil {
		return err
	}
	return tx.Commit()
}

func replaceBackupCodes(ctx context.Context, tx *sql.Tx, userID int64, codes []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM backup_codes WHERE user_id=?`, userID); err != nil {
		return err
	}
	for _, c := range codes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO backup_codes(user_id,code_hash) VALUES (?,?)`, userID, hashToken(c)); err != nil {
			return err
		}
	}
	return nil
}

// BackupCodesLeft counts a user's unused backup codes.
func (s *Store) BackupCodesLeft(ctx context.Context, userID int64) (int, error) {
	var n int
	return n, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM backup_codes WHERE user_id=?`, userID).Scan(&n)
}

func changed(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return nil
}

// Owner returns the owner's account.
func (s *Store) Owner(ctx context.Context) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users u WHERE u.role='owner' ORDER BY u.id LIMIT 1`))
}

// RecoverOwner gives the owner's account back to whoever controls the
// server: it sets a new password (if hash isn't empty) and/or turns off
// two-factor sign-in, and signs the account out everywhere. As with reset
// links, a new password also revokes the account's API tokens, which
// whoever had the account may have made.
func (s *Store) RecoverOwner(ctx context.Context, userID int64, hash string, noTwoFactor bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if hash != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=?`, hash, userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM api_tokens WHERE user_id=?`, userID); err != nil {
			return err
		}
	}
	if noTwoFactor {
		if err := disableTwoFactor(ctx, tx, userID); err != nil {
			return err
		}
	}
	for _, q := range []string{`DELETE FROM sessions WHERE user_id=?`, `DELETE FROM invites WHERE user_id=?`} {
		if _, err := tx.ExecContext(ctx, q, userID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
