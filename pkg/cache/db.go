package cache

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS caches (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    repo       TEXT    NOT NULL DEFAULT '',
    ref        TEXT    NOT NULL DEFAULT '',
    key        TEXT    NOT NULL,
    version    TEXT    NOT NULL,
    size       INTEGER NOT NULL DEFAULT 0,
    complete   INTEGER NOT NULL DEFAULT 0,
    used_at    INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_caches_key_version ON caches(key, version);
CREATE INDEX IF NOT EXISTS idx_caches_complete ON caches(complete);
CREATE INDEX IF NOT EXISTS idx_caches_used_at ON caches(used_at);
`

// scopeIndex is created after migrateScope so a pre-scoping database has
// the repo/ref columns by then.
const scopeIndex = `
CREATE INDEX IF NOT EXISTS idx_caches_scope ON caches(repo, ref, key, version);
`

// likeEscaper escapes the SQL LIKE metacharacters `%` and `_` (and the
// escape char `\` itself) so user-supplied prefixes are matched literally.
// Pair with `ESCAPE '\'` in the query.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// Cache represents a cache entry in the database.
type Cache struct {
	ID        int64
	Repo      string // owning repository, e.g. "org/name"; "" = legacy, unreadable
	Ref       string // full ref of the job that wrote it, e.g. "refs/heads/main"
	Key       string
	Version   string
	Size      int64
	Complete  bool
	UsedAt    int64
	CreatedAt int64
}

// OpenDB opens (or creates) a SQLite database in WAL mode.
func OpenDB(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening cache db: %w", err)
	}
	// SQLite WAL: one writer, concurrent readers. Keep a single connection
	// for writes and let the pool handle read concurrency.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("creating cache schema: %w", err)
	}
	if err := migrateScope(db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(scopeIndex); err != nil {
		db.Close()
		return nil, fmt.Errorf("creating cache scope index: %w", err)
	}
	return db, nil
}

// migrateScope adds the repo and ref columns to a database created before
// entries were scoped. Existing rows keep repo = ” and ref = ”, which no
// job scope matches, and GC deletes them.
func migrateScope(db *sql.DB) error {
	have := map[string]bool{}
	rows, err := db.Query(`SELECT name FROM pragma_table_info('caches')`)
	if err != nil {
		return fmt.Errorf("reading cache schema: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return fmt.Errorf("reading cache schema: %w", err)
		}
		have[name] = true
	}
	rows.Close()
	for _, col := range []string{"repo", "ref"} {
		if have[col] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE caches ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("adding cache column %s: %w", col, err)
		}
	}
	return nil
}

// FindCache looks up a complete cache entry of repo whose ref is one of
// refs, by key prefix list and version. Returns nil if no match. Refs are
// tried in order, and within a ref, keys in order with an exact match
// before a prefix match — GitHub's restore order. An empty repo never
// matches, so legacy unscoped rows are unreachable.
func FindCache(db *sql.DB, repo string, refs []string, keys []string, version string) (*Cache, error) {
	if repo == "" {
		return nil, nil
	}
	for _, ref := range refs {
		for _, prefix := range keys {
			// Exact match first.
			c, err := queryOne(db,
				`SELECT `+cacheCols+`
				 FROM caches
				 WHERE repo = ? AND ref = ? AND key = ? AND version = ? AND complete = 1
				 ORDER BY created_at DESC, id DESC LIMIT 1`, repo, ref, prefix, version)
			if err != nil {
				return nil, err
			}
			if c != nil {
				return c, nil
			}
			// Prefix match. Escape LIKE wildcards in the user-supplied prefix
			// — workflow restore-keys can include literal `%` or `_` and we
			// must not let those broaden the match.
			escaped := likeEscaper.Replace(prefix)
			c, err = queryOne(db,
				`SELECT `+cacheCols+`
				 FROM caches
				 WHERE repo = ? AND ref = ? AND key LIKE ? ESCAPE '\' AND version = ? AND complete = 1
				 ORDER BY created_at DESC, id DESC LIMIT 1`, repo, ref, escaped+"%", version)
			if err != nil {
				return nil, err
			}
			if c != nil {
				return c, nil
			}
		}
	}
	return nil, nil
}

// InsertCache creates a new cache entry and returns it with the assigned ID.
func InsertCache(db *sql.DB, c *Cache) error {
	now := time.Now().Unix()
	c.CreatedAt = now
	c.UsedAt = now
	res, err := db.Exec(
		`INSERT INTO caches (repo, ref, key, version, size, complete, used_at, created_at)
		 VALUES (?, ?, ?, ?, ?, 0, ?, ?)`,
		c.Repo, c.Ref, c.Key, c.Version, c.Size, c.UsedAt, c.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert cache: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("last insert id: %w", err)
	}
	c.ID = id
	return nil
}

// GetCache retrieves a cache entry by ID. Returns nil if not found.
func GetCache(db *sql.DB, id int64) (*Cache, error) {
	return queryOne(db,
		`SELECT `+cacheCols+` FROM caches WHERE id = ?`, id)
}

// CompleteCache marks a cache entry as complete with the final size.
func CompleteCache(db *sql.DB, id int64, size int64) error {
	_, err := db.Exec(`UPDATE caches SET complete = 1, size = ? WHERE id = ?`, size, id)
	return err
}

// TouchCache updates the used_at timestamp.
func TouchCache(db *sql.DB, id int64) {
	db.Exec(`UPDATE caches SET used_at = ? WHERE id = ?`, time.Now().Unix(), id) //nolint:errcheck
}

// OldestComplete returns the least recently used complete entry, or nil
// when there is none.
func OldestComplete(db *sql.DB) (*Cache, error) {
	return queryOne(db,
		`SELECT `+cacheCols+` FROM caches WHERE complete = 1 ORDER BY used_at ASC, id ASC LIMIT 1`)
}

// DeleteCache removes a cache entry by ID.
func DeleteCache(db *sql.DB, id int64) error {
	_, err := db.Exec(`DELETE FROM caches WHERE id = ?`, id)
	return err
}

// FindExpired returns cache entries matching the given conditions for GC.
func FindExpired(db *sql.DB, query string, args ...any) ([]*Cache, error) {
	rows, err := db.Query(
		`SELECT `+cacheCols+` FROM caches WHERE `+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAll(rows)
}

// FindDuplicates returns cache entries that have duplicates (same repo, ref,
// key and version), excluding the newest per group. Used for GC. Grouping by
// repo and ref keeps one scope's newer write from evicting another's entry.
func FindDuplicates(db *sql.DB, keepOlderThan int64) ([]*Cache, error) {
	// Find all complete caches that have a newer sibling with the same key+version,
	// excluding recently-used ones.
	rows, err := db.Query(`
		SELECT c.id, c.repo, c.ref, c.key, c.version, c.size, c.complete, c.used_at, c.created_at
		FROM caches c
		INNER JOIN (
			SELECT repo, ref, key, version, MAX(created_at) as max_created
			FROM caches
			WHERE complete = 1
			GROUP BY repo, ref, key, version
			HAVING COUNT(*) > 1
		) g ON c.repo = g.repo AND c.ref = g.ref AND c.key = g.key AND c.version = g.version
			AND c.created_at < g.max_created
		WHERE c.complete = 1 AND c.used_at < ?`, keepOlderThan)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAll(rows)
}

const cacheCols = `id, repo, ref, key, version, size, complete, used_at, created_at`

func queryOne(db *sql.DB, query string, args ...any) (*Cache, error) {
	c := &Cache{}
	err := db.QueryRow(query, args...).Scan(
		&c.ID, &c.Repo, &c.Ref, &c.Key, &c.Version, &c.Size, &c.Complete, &c.UsedAt, &c.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query cache: %w", err)
	}
	return c, nil
}

func scanAll(rows *sql.Rows) ([]*Cache, error) {
	var caches []*Cache
	for rows.Next() {
		c := &Cache{}
		if err := rows.Scan(&c.ID, &c.Repo, &c.Ref, &c.Key, &c.Version, &c.Size, &c.Complete, &c.UsedAt, &c.CreatedAt); err != nil {
			return nil, err
		}
		caches = append(caches, c)
	}
	return caches, rows.Err()
}
