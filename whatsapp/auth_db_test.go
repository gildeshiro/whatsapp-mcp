package whatsapp

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// whatsmeow decrypts inside transactions that read first and write later. With
// a deferred BEGIN, SQLite fails that upgrade at once with SQLITE_BUSY when
// another connection wrote meanwhile, ignoring busy_timeout, and the message
// is lost. Two such transactions must queue instead.
func TestAuthDBConcurrentReadThenWrite(t *testing.T) {
	db, err := sql.Open("sqlite", authDBDSN(filepath.ToSlash(filepath.Join(t.TempDir(), "auth.db"))))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE k (n INTEGER); INSERT INTO k VALUES (0)`); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	readThenWrite := func(afterRead func()) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var n int
		if err := tx.QueryRow(`SELECT n FROM k`).Scan(&n); err != nil {
			return err
		}
		afterRead()
		if _, err := tx.Exec(`UPDATE k SET n = ?`, n+1); err != nil {
			return err
		}
		return tx.Commit()
	}

	second := make(chan error, 1)
	first := readThenWrite(func() {
		go func() { second <- readThenWrite(func() {}) }()
		time.Sleep(300 * time.Millisecond) // the second one runs, or waits, here
	})
	if first != nil {
		t.Errorf("first transaction: %v", first)
	}
	if err := <-second; err != nil {
		t.Errorf("second transaction: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT n FROM k`).Scan(&n); err != nil || n != 2 {
		t.Errorf("n = %d (err %v), want 2", n, err)
	}
}
