package dbx

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"

	"followapi/internal/config"
)

type DB struct {
	*sql.DB
	Driver string // "mysql" or "sqlite"
}

type Queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func Open(cfg config.Config) (*DB, error) {
	if cfg.DBConnection == "sqlite" {
		dsn := cfg.DBDatabase
		if dsn == "" {
			dsn = ":memory:"
		}
		if !strings.Contains(dsn, "?") {
			dsn += "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
		}
		sqldb, err := sql.Open("sqlite", dsn)
		if err != nil {
			return nil, err
		}
		sqldb.SetMaxOpenConns(1)
		if err := sqldb.Ping(); err != nil {
			_ = sqldb.Close()
			return nil, err
		}
		return &DB{DB: sqldb, Driver: "sqlite"}, nil
	}

	dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?charset=utf8mb4&parseTime=true&loc=UTC&multiStatements=false&interpolateParams=true",
		cfg.DBUsername, cfg.DBPassword, cfg.DBHost, cfg.DBPort, cfg.DBDatabase,
	)
	sqldb, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	sqldb.SetMaxOpenConns(25)
	sqldb.SetMaxIdleConns(10)
	sqldb.SetConnMaxLifetime(5 * time.Minute)
	if err := sqldb.Ping(); err != nil {
		_ = sqldb.Close()
		return nil, err
	}
	return &DB{DB: sqldb, Driver: "mysql"}, nil
}

func (d *DB) IsSQLite() bool {
	return d.Driver == "sqlite"
}

func isDuplicateColErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate column") || strings.Contains(msg, "already exists")
}

// EnsureChatExtensions idempotently ensures chat reaction, hide, mute, soft-delete, and task comment mention schema elements exist on MySQL/SQLite.
func (d *DB) EnsureChatExtensions(ctx context.Context) error {
	var dummy any
	err := d.QueryRowContext(ctx, `SELECT deleted_at FROM messages LIMIT 1`).Scan(&dummy)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "unknown column") || strings.Contains(msg, "no such column") {
			ddl := `ALTER TABLE messages ADD COLUMN deleted_at TIMESTAMP NULL DEFAULT NULL`
			if d.IsSQLite() {
				ddl = `ALTER TABLE messages ADD COLUMN deleted_at TEXT`
			}
			if _, aerr := d.ExecContext(ctx, ddl); aerr != nil && !isDuplicateColErr(aerr) {
				return fmt.Errorf("add messages.deleted_at: %w", aerr)
			}
		}
	}

	err = d.QueryRowContext(ctx, `SELECT mentions FROM task_comments LIMIT 1`).Scan(&dummy)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "unknown column") || strings.Contains(msg, "no such column") {
			if _, aerr := d.ExecContext(ctx, `ALTER TABLE task_comments ADD COLUMN mentions TEXT NULL`); aerr != nil && !isDuplicateColErr(aerr) {
				return fmt.Errorf("add task_comments.mentions: %w", aerr)
			}
		}
	}

	err = d.QueryRowContext(ctx, `SELECT factors FROM ratings LIMIT 1`).Scan(&dummy)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "unknown column") || strings.Contains(msg, "no such column") {
			if _, aerr := d.ExecContext(ctx, `ALTER TABLE ratings ADD COLUMN factors TEXT NULL`); aerr != nil && !isDuplicateColErr(aerr) {
				return fmt.Errorf("add ratings.factors: %w", aerr)
			}
		}
	}

	err = d.QueryRowContext(ctx, `SELECT user_id FROM trial_members LIMIT 1`).Scan(&dummy)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "unknown column") || strings.Contains(msg, "no such column") {
			ddl := `ALTER TABLE trial_members ADD COLUMN user_id bigint(20) unsigned NULL DEFAULT NULL`
			if d.IsSQLite() {
				ddl = `ALTER TABLE trial_members ADD COLUMN user_id INTEGER`
			}
			if _, aerr := d.ExecContext(ctx, ddl); aerr != nil && !isDuplicateColErr(aerr) {
				return fmt.Errorf("add trial_members.user_id: %w", aerr)
			}
		}
	}

	err = d.QueryRowContext(ctx, `SELECT created_by FROM projects LIMIT 1`).Scan(&dummy)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "unknown column") || strings.Contains(msg, "no such column") {
			ddl := `ALTER TABLE projects ADD COLUMN created_by bigint(20) unsigned NULL DEFAULT NULL`
			if d.IsSQLite() {
				ddl = `ALTER TABLE projects ADD COLUMN created_by INTEGER REFERENCES users(id)`
			}
			if _, aerr := d.ExecContext(ctx, ddl); aerr != nil && !isDuplicateColErr(aerr) {
				return fmt.Errorf("add projects.created_by: %w", aerr)
			}
		}
	}
	if _, uerr := d.ExecContext(ctx, `
		UPDATE projects
		SET created_by = (SELECT actor_id FROM project_events WHERE project_id = projects.id AND kind = 'created' ORDER BY id ASC LIMIT 1)
		WHERE created_by IS NULL
	`); uerr != nil {
		return fmt.Errorf("backfill projects.created_by: %w", uerr)
	}

	if d.IsSQLite() {
		for _, stmt := range []string{
			`CREATE TABLE IF NOT EXISTS message_reactions (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
				user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				emoji TEXT NOT NULL,
				created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
				UNIQUE(message_id, user_id)
			)`,
			`CREATE TABLE IF NOT EXISTS message_hidden (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
				user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
				UNIQUE(message_id, user_id)
			)`,
			`CREATE TABLE IF NOT EXISTS chat_mutes (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				chat_key TEXT NOT NULL,
				user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				until TEXT,
				updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
				UNIQUE(chat_key, user_id)
			)`,
			`CREATE TABLE IF NOT EXISTS project_notes (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
				author_id INTEGER NOT NULL REFERENCES users(id),
				body TEXT NOT NULL,
				created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
			`CREATE TABLE IF NOT EXISTS task_helpers (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
				user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
				UNIQUE(task_id, user_id)
			)`,
			`CREATE TABLE IF NOT EXISTS trial_tasks (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				team_id INTEGER NOT NULL REFERENCES trial_teams(id) ON DELETE CASCADE,
				title TEXT NOT NULL,
				note TEXT,
				member_id INTEGER REFERENCES trial_members(id) ON DELETE SET NULL,
				due TEXT,
				status TEXT NOT NULL DEFAULT 'todo',
				done_at TEXT,
				created_by INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
		} {
			if _, err := d.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("ensure sqlite chat ext table: %w", err)
			}
		}
		return nil
	}

	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS message_reactions (
			id bigint(20) unsigned NOT NULL AUTO_INCREMENT,
			message_id bigint(20) unsigned NOT NULL,
			user_id bigint(20) unsigned NOT NULL,
			emoji varchar(32) NOT NULL,
			created_at timestamp NOT NULL DEFAULT current_timestamp(),
			PRIMARY KEY (id),
			UNIQUE KEY message_reactions_message_user_unique (message_id, user_id),
			KEY message_reactions_message_id_index (message_id),
			CONSTRAINT message_reactions_message_id_foreign FOREIGN KEY (message_id) REFERENCES messages (id) ON DELETE CASCADE,
			CONSTRAINT message_reactions_user_id_foreign FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS message_hidden (
			id bigint(20) unsigned NOT NULL AUTO_INCREMENT,
			message_id bigint(20) unsigned NOT NULL,
			user_id bigint(20) unsigned NOT NULL,
			created_at timestamp NOT NULL DEFAULT current_timestamp(),
			PRIMARY KEY (id),
			UNIQUE KEY message_hidden_message_user_unique (message_id, user_id),
			KEY message_hidden_user_id_index (user_id),
			CONSTRAINT message_hidden_message_id_foreign FOREIGN KEY (message_id) REFERENCES messages (id) ON DELETE CASCADE,
			CONSTRAINT message_hidden_user_id_foreign FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS chat_mutes (
			id bigint(20) unsigned NOT NULL AUTO_INCREMENT,
			chat_key varchar(32) NOT NULL,
			user_id bigint(20) unsigned NOT NULL,
			until timestamp NULL DEFAULT NULL,
			updated_at timestamp NOT NULL DEFAULT current_timestamp(),
			PRIMARY KEY (id),
			UNIQUE KEY chat_mutes_chat_key_user_id_unique (chat_key, user_id),
			KEY chat_mutes_user_id_index (user_id),
			CONSTRAINT chat_mutes_user_id_foreign FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS project_notes (
			id bigint(20) unsigned NOT NULL AUTO_INCREMENT,
			project_id bigint(20) unsigned NOT NULL,
			author_id bigint(20) unsigned NOT NULL,
			body text NOT NULL,
			created_at timestamp NOT NULL DEFAULT current_timestamp(),
			PRIMARY KEY (id),
			KEY project_notes_project_id_id_index (project_id, id),
			KEY project_notes_author_id_foreign (author_id),
			CONSTRAINT project_notes_author_id_foreign FOREIGN KEY (author_id) REFERENCES users (id),
			CONSTRAINT project_notes_project_id_foreign FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS task_helpers (
			id bigint(20) unsigned NOT NULL AUTO_INCREMENT,
			task_id bigint(20) unsigned NOT NULL,
			user_id bigint(20) unsigned NOT NULL,
			created_at timestamp NOT NULL DEFAULT current_timestamp(),
			PRIMARY KEY (id),
			UNIQUE KEY task_helpers_task_id_user_id_unique (task_id, user_id),
			KEY task_helpers_user_id_index (user_id),
			CONSTRAINT task_helpers_task_id_foreign FOREIGN KEY (task_id) REFERENCES tasks (id) ON DELETE CASCADE,
			CONSTRAINT task_helpers_user_id_foreign FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS trial_tasks (
			id bigint(20) unsigned NOT NULL AUTO_INCREMENT,
			team_id bigint(20) unsigned NOT NULL,
			title varchar(200) NOT NULL,
			note varchar(1000) DEFAULT NULL,
			member_id bigint(20) unsigned DEFAULT NULL,
			due date DEFAULT NULL,
			status enum('todo','doing','done') NOT NULL DEFAULT 'todo',
			done_at timestamp NULL DEFAULT NULL,
			created_by bigint(20) unsigned NOT NULL,
			created_at timestamp NOT NULL DEFAULT current_timestamp(),
			PRIMARY KEY (id),
			KEY trial_tasks_team_id_index (team_id),
			KEY trial_tasks_member_id_index (member_id),
			KEY trial_tasks_created_by_foreign (created_by),
			CONSTRAINT trial_tasks_team_id_foreign FOREIGN KEY (team_id) REFERENCES trial_teams (id) ON DELETE CASCADE,
			CONSTRAINT trial_tasks_member_id_foreign FOREIGN KEY (member_id) REFERENCES trial_members (id) ON DELETE SET NULL,
			CONSTRAINT trial_tasks_created_by_foreign FOREIGN KEY (created_by) REFERENCES users (id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	} {
		if _, err := d.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("ensure mysql chat ext table: %w", err)
		}
	}
	return nil
}

func (d *DB) ForUpdate() string {
	if d.Driver == "mysql" {
		return " FOR UPDATE"
	}
	return ""
}

func (d *DB) InsertIgnore() string {
	if d.Driver == "sqlite" {
		return "INSERT OR IGNORE"
	}
	return "INSERT IGNORE"
}

func (d *DB) Tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := d.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ParseTime flexibly parses time values scanned from MySQL or SQLite TEXT timestamps.
func ParseTime(v any) *time.Time {
	if v == nil {
		return nil
	}
	switch t := v.(type) {
	case time.Time:
		u := t.UTC()
		return &u
	case []byte:
		return ParseTimeString(string(t))
	case string:
		return ParseTimeString(t)
	default:
		return ParseTimeString(fmt.Sprint(v))
	}
}

func ParseTimeString(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" || s == "<nil>" {
		return nil
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, s); err == nil {
			u := parsed.UTC()
			return &u
		}
	}
	return nil
}

func ParseDateOnly(v any) *string {
	if v == nil {
		return nil
	}
	switch t := v.(type) {
	case time.Time:
		s := t.Format("2006-01-02")
		return &s
	case []byte:
		return parseDateStr(string(t))
	case string:
		return parseDateStr(t)
	default:
		return parseDateStr(fmt.Sprint(v))
	}
}

func parseDateStr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" || s == "<nil>" {
		return nil
	}
	if len(s) >= 10 {
		d := s[:10]
		return &d
	}
	return &s
}

func FormatDBTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05")
}

func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "unique constraint failed") ||
		strings.Contains(msg, "error 1062")
}

// Placeholders returns "?, ?, ..." of length n.
func Placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "?"
	}
	return strings.Join(parts, ",")
}

func Int64Args(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
