// Package store is PocketForge's SQLite persistence layer.
// Tuned for phone flash storage: WAL, synchronous=NORMAL, temp_store=MEMORY,
// single open connection (SQLite writes are serialized anyway).
package store

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound   = errors.New("not found")
	ErrExists     = errors.New("already exists")
	ErrForbidden  = errors.New("forbidden")
	ErrValidation = errors.New("validation error")
)

type Store struct{ DB *sql.DB }

type User struct {
	ID            int64
	Username      string
	Email         string
	DisplayName   string
	Bio           string
	PassHash      string // never exposed to templates
	IsAdmin       bool
	CanCreateRepo bool
	CreatedAt     time.Time
}

type Repo struct {
	ID            int64
	OwnerKind     string // "user" | "org"
	OwnerID       int64
	OwnerName     string
	Name          string
	Description   string
	Visibility    string // "public" | "private"
	DefaultBranch string
	ForkedFromID  *int64
	StarCount     int
	ForkCount     int
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

type Org struct {
	ID        int64
	Name      string
	CreatorID int64
	CreatedAt time.Time
}

type Issue struct {
	ID        int64
	RepoID    int64
	Number    int64
	AuthorID  int64
	Author    string
	Title     string
	Body      string
	State     string // open | closed
	CreatedAt time.Time
	UpdatedAt time.Time
}

type Comment struct {
	ID         int64
	TargetType string // issue | pull
	TargetID   int64
	AuthorID   int64
	Author     string
	Body       string
	CreatedAt  time.Time
}

type Pull struct {
	ID           int64
	RepoID       int64 // target repo
	Number       int64
	SourceRepoID int64
	SourceOwner  string
	SourceName   string
	SourceBranch string
	TargetBranch string
	AuthorID     int64
	Author       string
	Title        string
	Body         string
	State        string // open | merged | closed
	MergedBy     int64
	MergedAt     *time.Time
	MergeCommit  string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type Release struct {
	ID        int64
	RepoID    int64
	Tag       string
	Name      string
	Notes     string
	AuthorID  int64
	Author    string
	CreatedAt time.Time
}

type Webhook struct {
	ID        int64
	RepoID    int64
	URL       string
	Secret    string
	Events    string
	Active    bool
	CreatedAt time.Time
}

type Token struct {
	ID        int64
	UserID    int64
	Name      string
	Scope     string // read | write
	ExpiresAt time.Time
	CreatedAt time.Time
	LastUsed  *time.Time
}

func Open(path string) (*Store, error) {
	// Pragma-tuning via DSN: applied to every connection.
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=cache_size(-16000)&_pragma=journal_size_limit(4194304)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // serialize writes; prevents "database is locked" storms on phone flash
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	s := &Store{DB: db}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate() error {
	schema := `
CREATE TABLE IF NOT EXISTS users(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 username TEXT NOT NULL UNIQUE COLLATE NOCASE,
 email TEXT NOT NULL DEFAULT '',
 display_name TEXT NOT NULL DEFAULT '',
 bio TEXT NOT NULL DEFAULT '',
 pass_hash TEXT NOT NULL,
 is_admin INTEGER NOT NULL DEFAULT 0,
 can_create_repo INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS sessions(
 token_hash TEXT PRIMARY KEY,
 user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 expires_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS tokens(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 name TEXT NOT NULL DEFAULT '',
 token_hash TEXT NOT NULL UNIQUE,
 created_at TEXT NOT NULL DEFAULT (datetime('now')),
 last_used TEXT
);
CREATE TABLE IF NOT EXISTS orgs(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 name TEXT NOT NULL UNIQUE COLLATE NOCASE,
 creator_id INTEGER NOT NULL REFERENCES users(id),
 created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS org_members(
 org_id INTEGER NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 role TEXT NOT NULL DEFAULT 'member',
 PRIMARY KEY(org_id,user_id)
);
CREATE TABLE IF NOT EXISTS repos(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 owner_kind TEXT NOT NULL DEFAULT 'user',
 owner_id INTEGER NOT NULL,
 name TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 visibility TEXT NOT NULL DEFAULT 'public',
 default_branch TEXT NOT NULL DEFAULT 'main',
 forked_from_id INTEGER REFERENCES repos(id) ON DELETE SET NULL,
 created_at TEXT NOT NULL DEFAULT (datetime('now')),
 updated_at TEXT NOT NULL DEFAULT (datetime('now')),
 UNIQUE(owner_kind,owner_id,name)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_repos_owner_name ON repos(owner_kind,owner_id,name COLLATE NOCASE);
CREATE TABLE IF NOT EXISTS collaborators(
 repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
 user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 permission TEXT NOT NULL DEFAULT 'read',
 PRIMARY KEY(repo_id,user_id)
);
CREATE TABLE IF NOT EXISTS stars(
 repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
 user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 PRIMARY KEY(repo_id,user_id)
);
CREATE TABLE IF NOT EXISTS issues(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
 number INTEGER NOT NULL,
 author_id INTEGER NOT NULL REFERENCES users(id),
 title TEXT NOT NULL,
 body TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL DEFAULT 'open',
 created_at TEXT NOT NULL DEFAULT (datetime('now')),
 updated_at TEXT NOT NULL DEFAULT (datetime('now')),
 UNIQUE(repo_id,number)
);
CREATE TABLE IF NOT EXISTS pulls(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
 number INTEGER NOT NULL,
 source_repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
 source_branch TEXT NOT NULL,
 target_branch TEXT NOT NULL,
 author_id INTEGER NOT NULL REFERENCES users(id),
 title TEXT NOT NULL,
 body TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL DEFAULT 'open',
 merged_by INTEGER NOT NULL DEFAULT 0,
 merged_at TEXT,
 merge_commit TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL DEFAULT (datetime('now')),
 updated_at TEXT NOT NULL DEFAULT (datetime('now')),
 UNIQUE(repo_id,number)
);
CREATE TABLE IF NOT EXISTS comments(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 target_type TEXT NOT NULL,
 target_id INTEGER NOT NULL,
 author_id INTEGER NOT NULL REFERENCES users(id),
 body TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS releases(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
 tag TEXT NOT NULL,
 name TEXT NOT NULL DEFAULT '',
 notes TEXT NOT NULL DEFAULT '',
 author_id INTEGER NOT NULL REFERENCES users(id),
 created_at TEXT NOT NULL DEFAULT (datetime('now')),
 UNIQUE(repo_id,tag)
);
CREATE TABLE IF NOT EXISTS webhooks(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
 url TEXT NOT NULL,
 secret TEXT NOT NULL DEFAULT '',
 events TEXT NOT NULL DEFAULT '*',
 active INTEGER NOT NULL DEFAULT 1,
 created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS settings(
 key TEXT PRIMARY KEY,
 value TEXT NOT NULL
);
INSERT OR IGNORE INTO settings(key,value) VALUES('registration_open','1'); -- open signup (instance owner's choice); admin can close in /admin. Register the first (admin) account immediately on a private network.
CREATE INDEX IF NOT EXISTS idx_repos_forked ON repos(forked_from_id);
CREATE INDEX IF NOT EXISTS idx_repos_vis_updated ON repos(visibility,updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_comments_target ON comments(target_type,target_id,id);
CREATE INDEX IF NOT EXISTS idx_webhooks_repo ON webhooks(repo_id);
CREATE INDEX IF NOT EXISTS idx_tokens_user ON tokens(user_id);
CREATE INDEX IF NOT EXISTS idx_stars_user ON stars(user_id);
CREATE INDEX IF NOT EXISTS idx_collab_user ON collaborators(user_id);
CREATE INDEX IF NOT EXISTS idx_orgmembers_user ON org_members(user_id);
CREATE INDEX IF NOT EXISTS idx_issues_repo_state ON issues(repo_id,state,number DESC);
CREATE INDEX IF NOT EXISTS idx_pulls_repo_state ON pulls(repo_id,state,number DESC);
CREATE INDEX IF NOT EXISTS idx_releases_repo ON releases(repo_id,id DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);
CREATE INDEX IF NOT EXISTS idx_repos_owner ON repos(owner_kind,owner_id,name);
`
	_, err := s.DB.Exec(schema)
	if err != nil {
		return err
	}
	// Additive migrations for pre-existing databases (ignore "duplicate column").
	_, _ = s.DB.Exec(`ALTER TABLE tokens ADD COLUMN expires_at TEXT NOT NULL DEFAULT ''`)
	_, _ = s.DB.Exec(`ALTER TABLE tokens ADD COLUMN scope TEXT NOT NULL DEFAULT 'write'`)
	// Backfill legacy tokens: 90-day grace from upgrade, then they expire.
	_, _ = s.DB.Exec(`UPDATE tokens SET expires_at=datetime('now','+90 days') WHERE expires_at=''`)
	_, _ = s.DB.Exec(`UPDATE tokens SET scope='write' WHERE scope=''`)
	_, _ = s.DB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	// Purge long-expired sessions opportunistically.
	_, _ = s.DB.Exec(`DELETE FROM sessions WHERE expires_at < datetime('now')`)
	return nil
}

func clampText(s string, maxRunes int) string {
	// RuneCount allocates nothing; only walk decode when actually over.
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}
func clampLimit(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// ---------- password hashing (PBKDF2-HMAC-SHA256, stdlib only) ----------

func pbkdf2(password, salt []byte, iter, keyLen int) []byte {
	hLen := sha256.Size
	numBlocks := (keyLen + hLen - 1) / hLen
	var dk []byte
	for block := 1; block <= numBlocks; block++ {
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		mac.Write([]byte{0, 0, 0, byte(block)})
		u := mac.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for i := 1; i < iter; i++ {
			mac = hmac.New(sha256.New, password)
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

const pbkdf2Iter = 600000

var dummyHash = func() string {
	h, _ := HashPassword("dummy-password-for-timing-equalization")
	return h
}()

func HashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	const iter = pbkdf2Iter
	h := pbkdf2([]byte(pw), salt, iter, 32)
	return fmt.Sprintf("pbkdf2$%d$%s$%s", iter, hex.EncodeToString(salt), hex.EncodeToString(h)), nil
}

func CheckPassword(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2" {
		return false
	}
	var iter int
	fmt.Sscanf(parts[1], "%d", &iter)
	if iter <= 0 || iter > 1000000 {
		return false // clamp: a corrupt/imported hash must not hang login forever
	}
	salt, err1 := hex.DecodeString(parts[2])
	want, err2 := hex.DecodeString(parts[3])
	if err1 != nil || err2 != nil || iter <= 0 {
		return false
	}
	got := pbkdf2([]byte(pw), salt, iter, len(want))
	return hmac.Equal(got, want)
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// ---------- users / sessions / tokens ----------

func (s *Store) UserCount() int {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n
}

func (s *Store) Register(username, email, password string) (*User, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if username == "" || password == "" {
		return nil, ErrValidation
	}
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	// Atomic first-admin claim: count+insert inside ONE transaction holding
	// the pool's single connection, so two concurrent registrations on a
	// fresh install cannot both become admin. (Hashing happens BEFORE the
	// tx precisely so the race window is inside the tx, not before it.)
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Shared user/org namespace: a username may not shadow an org (and vice versa).
	var orgClash int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM orgs WHERE name=? COLLATE NOCASE`, username).Scan(&orgClash); err != nil {
		return nil, err
	}
	if orgClash > 0 {
		return nil, ErrExists
	}
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return nil, err
	}
	isAdmin, canCreate := 0, 0
	if count == 0 {
		isAdmin, canCreate = 1, 1 // first account = instance admin (you)
	}
	res, err := tx.Exec(`INSERT INTO users(username,email,pass_hash,is_admin,can_create_repo) VALUES(?,?,?,?,?)`,
		username, clampText(strings.TrimSpace(email), 500), hash, isAdmin, canCreate)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.UserByID(id)
}

func (s *Store) CreateUserByAdmin(username, email, password string, canCreate bool) (*User, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	var orgClash int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM orgs WHERE name=? COLLATE NOCASE`, username).Scan(&orgClash)
	if orgClash > 0 {
		return nil, ErrExists
	}
	cc := 0
	if canCreate {
		cc = 1
	}
	res, err := s.DB.Exec(`INSERT INTO users(username,email,pass_hash,can_create_repo) VALUES(?,?,?,?)`, username, strings.TrimSpace(email), hash, cc)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.UserByID(id)
}

const userCols = `id,username,email,display_name,bio,pass_hash,is_admin,can_create_repo,created_at`

func scanUser(sc interface{ Scan(...any) error }) (*User, error) {
	u := &User{}
	var isAdmin, canCreate int
	var created string
	if err := sc.Scan(&u.ID, &u.Username, &u.Email, &u.DisplayName, &u.Bio, &u.PassHash, &isAdmin, &canCreate, &created); err != nil {
		return nil, err
	}
	u.IsAdmin = isAdmin == 1
	u.CanCreateRepo = canCreate == 1
	u.CreatedAt = parseTime(created)
	return u, nil
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", time.RFC1123} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (s *Store) UserByID(id int64) (*User, error) {
	return scanUser(s.DB.QueryRow(`SELECT `+userCols+` FROM users WHERE id=?`, id))
}
func (s *Store) UserByUsername(name string) (*User, error) {
	return scanUser(s.DB.QueryRow(`SELECT `+userCols+` FROM users WHERE username=? COLLATE NOCASE`, name))
}
func (s *Store) Authenticate(username, password string) (*User, error) {
	u, err := s.UserByUsername(username)
	if err != nil {
		// Dummy verification so unknown-user logins take the same time as
		// wrong-password ones (no username enumeration by timing).
		_ = CheckPassword(dummyHash, password)
		return nil, ErrNotFound
	}
	if !CheckPassword(u.PassHash, password) {
		return nil, ErrNotFound
	}
	// Transparent rehash when stored cost is below current policy (closes
	// the legacy-hash timing gap over successive logins).
	var storedIter int
	if parts := strings.Split(u.PassHash, "$"); len(parts) == 4 {
		fmt.Sscanf(parts[1], "%d", &storedIter)
	}
	if storedIter > 0 && storedIter < pbkdf2Iter {
		if h, err := HashPassword(password); err == nil {
			_, _ = s.DB.Exec(`UPDATE users SET pass_hash=? WHERE id=?`, h, u.ID)
		}
	}
	return u, nil
}
func (s *Store) ListUsers() ([]*User, error) {
	rows, err := s.DB.Query(`SELECT ` + userCols + ` FROM users ORDER BY id LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
func (s *Store) SetCanCreate(userID int64, v bool) error {
	n := 0
	if v {
		n = 1
	}
	_, err := s.DB.Exec(`UPDATE users SET can_create_repo=? WHERE id=?`, n, userID)
	return err
}
func (s *Store) SetAdmin(userID int64, v bool) error {
	n := 0
	if v {
		n = 1
	}
	_, err := s.DB.Exec(`UPDATE users SET is_admin=? WHERE id=?`, n, userID)
	return err
}
func (s *Store) UpdateProfile(userID int64, display, bio string) error {
	_, err := s.DB.Exec(`UPDATE users SET display_name=?, bio=? WHERE id=?`, clampText(strings.TrimSpace(display), 100), clampText(strings.TrimSpace(bio), 2000), userID)
	return err
}
func (s *Store) SetPassword(userID int64, pw string) error {
	h, err := HashPassword(pw)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`UPDATE users SET pass_hash=? WHERE id=?`, h, userID)
	return err
}

func (s *Store) CreateSession(userID int64) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	exp := time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	_, err := s.DB.Exec(`INSERT INTO sessions(token_hash,user_id,expires_at) VALUES(?,?,?)`, hashToken(tok), userID, exp)
	return tok, err
}
func (s *Store) SessionUser(tok string) (*User, error) {
	if tok == "" {
		return nil, ErrNotFound
	}
	// Single JOIN including expiry (checked in Go; RFC3339 vs SQL now() formats differ).
	var exp string
	row := s.DB.QueryRow(`SELECT u.id,u.username,u.email,u.display_name,u.bio,u.pass_hash,u.is_admin,u.can_create_repo,u.created_at,s.expires_at FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.token_hash=?`, hashToken(tok))
	u := &User{}
	var isAdmin, canCreate int
	var created string
	if err := row.Scan(&u.ID, &u.Username, &u.Email, &u.DisplayName, &u.Bio, &u.PassHash, &isAdmin, &canCreate, &created, &exp); err != nil {
		return nil, ErrNotFound
	}
	u.IsAdmin, u.CanCreateRepo, u.CreatedAt = isAdmin == 1, canCreate == 1, parseTime(created)
	if parseTime(exp).Before(time.Now()) {
		_, _ = s.DB.Exec(`DELETE FROM sessions WHERE token_hash=?`, hashToken(tok))
		return nil, ErrNotFound
	}
	return u, nil
}
func (s *Store) DeleteSession(tok string) error {
	_, err := s.DB.Exec(`DELETE FROM sessions WHERE token_hash=?`, hashToken(tok))
	return err
}

func (s *Store) CreateToken(userID int64, name string) (string, error) {
	return s.CreateTokenScope(userID, name, "write")
}

func (s *Store) CreateTokenScope(userID int64, name, scope string) (string, error) {
	if scope == "" {
		scope = "write"
	}
	if scope != "read" && scope != "write" {
		return "", ErrValidation
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := "pf_" + hex.EncodeToString(b)
	exp := time.Now().Add(90 * 24 * time.Hour).UTC().Format(time.RFC3339)
	_, err := s.DB.Exec(`INSERT INTO tokens(user_id,name,token_hash,scope,expires_at) VALUES(?,?,?,?,?)`, userID, clampText(name, 100), hashToken(tok), scope, exp)
	return tok, err
}

// TokenAuth resolves a token to (user, scope). Tokens expire after 90 days.
// last_used is throttled to at most one write per hour (it holds the single
// SQLite connection hostage on every git request otherwise).
func (s *Store) TokenAuth(tok string) (*User, string, error) {
	if tok == "" || !strings.HasPrefix(tok, "pf_") {
		return nil, "", ErrNotFound
	}
	row := s.DB.QueryRow(`SELECT u.id,u.username,u.email,u.display_name,u.bio,u.pass_hash,u.is_admin,u.can_create_repo,u.created_at,t.scope,t.expires_at FROM tokens t JOIN users u ON u.id=t.user_id WHERE t.token_hash=?`, hashToken(tok))
	u := &User{}
	var isAdmin, canCreate int
	var created, scope, exp string
	if err := row.Scan(&u.ID, &u.Username, &u.Email, &u.DisplayName, &u.Bio, &u.PassHash, &isAdmin, &canCreate, &created, &scope, &exp); err != nil {
		return nil, "", ErrNotFound
	}
	u.IsAdmin, u.CanCreateRepo, u.CreatedAt = isAdmin == 1, canCreate == 1, parseTime(created)
	// Fail closed: legacy rows were backfilled at migration; an empty expiry
	// or an unknown scope on any other row is treated as invalid.
	if exp == "" || parseTime(exp).Before(time.Now()) {
		return nil, "", ErrNotFound
	}
	if scope != "read" && scope != "write" {
		return nil, "", ErrNotFound
	}
	_, _ = s.DB.Exec(`UPDATE tokens SET last_used=datetime('now') WHERE token_hash=? AND (last_used IS NULL OR last_used < datetime('now','-1 hour'))`, hashToken(tok))
	return u, scope, nil
}

func (s *Store) TokenUser(tok string) (*User, error) {
	u, _, err := s.TokenAuth(tok)
	return u, err
}

func (s *Store) RevokeAllTokens(userID int64) error {
	_, err := s.DB.Exec(`DELETE FROM tokens WHERE user_id=?`, userID)
	return err
}
func (s *Store) RevokeAllSessions(userID int64, exceptPlainToken string) error {
	if exceptPlainToken != "" {
		_, err := s.DB.Exec(`DELETE FROM sessions WHERE user_id=? AND token_hash<>?`, userID, hashToken(exceptPlainToken))
		return err
	}
	_, err := s.DB.Exec(`DELETE FROM sessions WHERE user_id=?`, userID)
	return err
}
func (s *Store) ListTokens(userID int64) ([]*Token, error) {
	rows, err := s.DB.Query(`SELECT id,user_id,name,scope,expires_at,created_at,last_used FROM tokens WHERE user_id=? ORDER BY id DESC LIMIT 100`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Token
	for rows.Next() {
		t := &Token{}
		var c, exp string
		var last sql.NullString
		if err := rows.Scan(&t.ID, &t.UserID, &t.Name, &t.Scope, &exp, &c, &last); err != nil {
			return nil, err
		}
		if exp != "" {
			t.ExpiresAt = parseTime(exp)
		}
		t.CreatedAt = parseTime(c)
		if last.Valid {
			lt := parseTime(last.String)
			t.LastUsed = &lt
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (s *Store) RevokeToken(userID, tokenID int64) error {
	_, err := s.DB.Exec(`DELETE FROM tokens WHERE id=? AND user_id=?`, tokenID, userID)
	return err
}

// AuthForGit accepts (username, password-or-token) as git clients send it.
// A token in the password field must belong to the named username (when one
// is present) — tokens in the username field are NOT accepted any more.
func (s *Store) AuthForGit(username, secret string) (*User, error) {
	if u, _, err := s.TokenAuth(secret); err == nil {
		if username == "" || strings.EqualFold(username, u.Username) {
			return u, nil
		}
		return nil, ErrNotFound
	}
	if username != "" && secret != "" {
		if u, err := s.Authenticate(username, secret); err == nil {
			return u, nil
		}
	}
	return nil, ErrNotFound
}

func (s *Store) AuthScopeForGit(username, secret string) (*User, string, error) {
	if u, scope, err := s.TokenAuth(secret); err == nil {
		if username == "" || strings.EqualFold(username, u.Username) {
			return u, scope, nil
		}
		return nil, "", ErrNotFound
	}
	if username != "" && secret != "" {
		if u, err := s.Authenticate(username, secret); err == nil {
			return u, "write", nil
		}
	}
	return nil, "", ErrNotFound
}

// ---------- settings ----------

func (s *Store) GetSetting(k string) string {
	var v string
	_ = s.DB.QueryRow(`SELECT value FROM settings WHERE key=?`, k).Scan(&v)
	return v
}
func (s *Store) SetSetting(k, v string) error {
	_, err := s.DB.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v)
	return err
}
func (s *Store) RegistrationOpen() bool {
	if s.UserCount() == 0 {
		return true
	}
	return s.GetSetting("registration_open") != "0"
}

// ---------- orgs ----------

func (s *Store) CreateOrg(name string, creatorID int64) (*Org, error) {
	name = clampText(strings.ToLower(strings.TrimSpace(name)), 64)
	// Check+insert in ONE tx on the single-connection pool: closes the
	// register-vs-org-create namespace race.
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var userClash int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE username=? COLLATE NOCASE`, name).Scan(&userClash); err != nil {
		return nil, err
	}
	if userClash > 0 {
		return nil, ErrExists // shared namespace with usernames
	}
	res, err := tx.Exec(`INSERT INTO orgs(name,creator_id) VALUES(?,?)`, name, creatorID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	if _, err := tx.Exec(`INSERT INTO org_members(org_id,user_id,role) VALUES(?,?, 'admin')`, id, creatorID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Org{ID: id, Name: name, CreatorID: creatorID}, nil
}
func (s *Store) OrgByName(name string) (*Org, error) {
	o := &Org{}
	var c string
	err := s.DB.QueryRow(`SELECT id,name,creator_id,created_at FROM orgs WHERE name=? COLLATE NOCASE`, name).Scan(&o.ID, &o.Name, &o.CreatorID, &c)
	if err != nil {
		return nil, ErrNotFound
	}
	o.CreatedAt = parseTime(c)
	return o, nil
}
func (s *Store) OrgByID(id int64) (*Org, error) {
	o := &Org{}
	var c string
	err := s.DB.QueryRow(`SELECT id,name,creator_id,created_at FROM orgs WHERE id=?`, id).Scan(&o.ID, &o.Name, &o.CreatorID, &c)
	if err != nil {
		return nil, ErrNotFound
	}
	o.CreatedAt = parseTime(c)
	return o, nil
}
func (s *Store) OrgRole(orgID, userID int64) string {
	var r string
	_ = s.DB.QueryRow(`SELECT role FROM org_members WHERE org_id=? AND user_id=?`, orgID, userID).Scan(&r)
	return r
}
func (s *Store) AddOrgMember(orgID, userID int64, role string) error {
	if role != "admin" {
		role = "member"
	}
	_, err := s.DB.Exec(`INSERT INTO org_members(org_id,user_id,role) VALUES(?,?,?) ON CONFLICT(org_id,user_id) DO UPDATE SET role=excluded.role`, orgID, userID, role)
	return err
}
func (s *Store) ListOrgMembers(orgID int64) ([]*User, []*string, error) {
	rows, err := s.DB.Query(`SELECT u.id,u.username,u.email,u.display_name,u.bio,u.pass_hash,u.is_admin,u.can_create_repo,u.created_at,m.role FROM org_members m JOIN users u ON u.id=m.user_id WHERE m.org_id=? ORDER BY u.username LIMIT 500`, orgID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var users []*User
	var roles []*string
	for rows.Next() {
		u := &User{}
		var ia, cc int
		var c, role string
		if err := rows.Scan(&u.ID, &u.Username, &u.Email, &u.DisplayName, &u.Bio, &u.PassHash, &ia, &cc, &c, &role); err != nil {
			return nil, nil, err
		}
		u.IsAdmin, u.CanCreateRepo, u.CreatedAt = ia == 1, cc == 1, parseTime(c)
		r := role
		users = append(users, u)
		roles = append(roles, &r)
	}
	return users, roles, rows.Err()
}
func (s *Store) OrgsForUser(userID int64) ([]*Org, error) {
	rows, err := s.DB.Query(`SELECT o.id,o.name,o.creator_id,o.created_at FROM orgs o JOIN org_members m ON m.org_id=o.id WHERE m.user_id=? ORDER BY o.name LIMIT 100`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Org
	for rows.Next() {
		o := &Org{}
		var c string
		if err := rows.Scan(&o.ID, &o.Name, &o.CreatorID, &c); err != nil {
			return nil, err
		}
		o.CreatedAt = parseTime(c)
		out = append(out, o)
	}
	return out, rows.Err()
}

// ---------- repos ----------

const repoCols = `r.id,r.owner_kind,r.owner_id,
 CASE WHEN r.owner_kind='org' THEN COALESCE(o.name,'') ELSE COALESCE(u.username,'') END,
 r.name,r.description,r.visibility,r.default_branch,r.forked_from_id,r.created_at,r.updated_at,
 (SELECT COUNT(*) FROM stars st WHERE st.repo_id=r.id),
 (SELECT COUNT(*) FROM repos f WHERE f.forked_from_id=r.id)`

const repoJoin = ` FROM repos r
 LEFT JOIN users u ON r.owner_kind='user' AND u.id=r.owner_id
 LEFT JOIN orgs o ON r.owner_kind='org' AND o.id=r.owner_id`

func scanRepo(sc interface{ Scan(...any) error }) (*Repo, error) {
	r := &Repo{}
	var fork sql.NullInt64
	var c, upd string
	if err := sc.Scan(&r.ID, &r.OwnerKind, &r.OwnerID, &r.OwnerName, &r.Name, &r.Description, &r.Visibility, &r.DefaultBranch, &fork, &c, &upd, &r.StarCount, &r.ForkCount); err != nil {
		return nil, err
	}
	if fork.Valid {
		v := fork.Int64
		r.ForkedFromID = &v
	}
	r.CreatedAt, r.UpdatedAt = parseTime(c), parseTime(upd)
	return r, nil
}

func (s *Store) CreateRepo(ownerKind string, ownerID int64, name, desc, vis string, forkFrom *int64) (*Repo, error) {
	name = strings.TrimSpace(name)
	desc = clampText(strings.TrimSpace(desc), 500)
	if name == "" {
		return nil, ErrValidation
	}
	if ownerID <= 0 || (ownerKind != "user" && ownerKind != "org") {
		return nil, ErrValidation
	}
	if vis == "" {
		vis = "private" // fail closed on omitted visibility
	}
	if vis != "private" && vis != "public" {
		return nil, ErrValidation // fail closed on typos like "Private"
	}
	var res sql.Result
	var err error
	if forkFrom != nil {
		res, err = s.DB.Exec(`INSERT INTO repos(owner_kind,owner_id,name,description,visibility,forked_from_id) VALUES(?,?,?,?,?,?)`, ownerKind, ownerID, name, desc, vis, *forkFrom)
	} else {
		res, err = s.DB.Exec(`INSERT INTO repos(owner_kind,owner_id,name,description,visibility) VALUES(?,?,?,?,?)`, ownerKind, ownerID, name, desc, vis)
	}
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.RepoByID(id)
}
func (s *Store) RepoByID(id int64) (*Repo, error) {
	r, err := scanRepo(s.DB.QueryRow(`SELECT `+repoCols+repoJoin+` WHERE r.id=?`, id))
	if err != nil {
		return nil, ErrNotFound
	}
	return r, nil
}
func (s *Store) RepoByOwnerName(owner, name string) (*Repo, error) {
	name = strings.TrimSuffix(name, ".git")
	// Indexed two-step lookup (was: OR-join scan on every git request).
	// 1) user owner
	var uid int64
	if err := s.DB.QueryRow(`SELECT id FROM users WHERE username=? COLLATE NOCASE`, owner).Scan(&uid); err == nil {
		r, err := scanRepo(s.DB.QueryRow(`SELECT `+repoCols+repoJoin+` WHERE r.owner_kind='user' AND r.owner_id=? AND r.name=? COLLATE NOCASE`, uid, name))
		if err == nil {
			return r, nil
		}
	}
	// 2) org owner
	var oid int64
	if err := s.DB.QueryRow(`SELECT id FROM orgs WHERE name=? COLLATE NOCASE`, owner).Scan(&oid); err == nil {
		r, err := scanRepo(s.DB.QueryRow(`SELECT `+repoCols+repoJoin+` WHERE r.owner_kind='org' AND r.owner_id=? AND r.name=? COLLATE NOCASE`, oid, name))
		if err == nil {
			return r, nil
		}
	}
	return nil, ErrNotFound
}
func (s *Store) listRepos(query string, args ...any) ([]*Repo, error) {
	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) ListPublicRepos(limit int) ([]*Repo, error) {
	limit = clampLimit(limit, 100, 500)
	return s.listRepos(`SELECT `+repoCols+repoJoin+` WHERE r.visibility='public' ORDER BY r.updated_at DESC LIMIT ?`, limit)
}
func (s *Store) SearchRepos(q string, limit int) ([]*Repo, error) {
	limit = clampLimit(limit, 50, 100)
	like := "%" + q + "%"
	return s.listRepos(`SELECT `+repoCols+repoJoin+` WHERE r.visibility='public' AND (r.name LIKE ? OR r.description LIKE ?) ORDER BY r.updated_at DESC LIMIT ?`, like, like, limit)
}
func (s *Store) ReposByOwnerName(owner string) ([]*Repo, error) {
	// Indexed two-step (was OR-join scan).
	var uid int64
	if err := s.DB.QueryRow(`SELECT id FROM users WHERE username=? COLLATE NOCASE`, owner).Scan(&uid); err == nil {
		return s.listRepos(`SELECT `+repoCols+repoJoin+` WHERE r.owner_kind='user' AND r.owner_id=? ORDER BY r.name LIMIT 200`, uid)
	}
	var oid int64
	if err := s.DB.QueryRow(`SELECT id FROM orgs WHERE name=? COLLATE NOCASE`, owner).Scan(&oid); err == nil {
		return s.listRepos(`SELECT `+repoCols+repoJoin+` WHERE r.owner_kind='org' AND r.owner_id=? ORDER BY r.name LIMIT 200`, oid)
	}
	return nil, nil
}
func (s *Store) ReposForUser(userID int64) ([]*Repo, error) {
	own, err := s.listRepos(`SELECT `+repoCols+repoJoin+` WHERE (r.owner_kind='user' AND r.owner_id=?) OR r.id IN (SELECT repo_id FROM collaborators WHERE user_id=?) ORDER BY r.updated_at DESC LIMIT 200`, userID, userID)
	if err != nil {
		return nil, err
	}
	orgRepos, err := s.listRepos(`SELECT `+repoCols+repoJoin+` WHERE r.owner_kind='org' AND r.owner_id IN (SELECT org_id FROM org_members WHERE user_id=?) ORDER BY r.updated_at DESC LIMIT 200`, userID)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	out := own
	for _, r := range own {
		seen[r.ID] = true
	}
	for _, r := range orgRepos {
		if !seen[r.ID] {
			out = append(out, r)
		}
	}
	return out, nil
}
func (s *Store) StarredRepos(userID int64) ([]*Repo, error) {
	return s.listRepos(`SELECT `+repoCols+repoJoin+` WHERE r.id IN (SELECT repo_id FROM stars WHERE user_id=?) ORDER BY r.updated_at DESC LIMIT 200`, userID)
}
func (s *Store) UpdateRepo(id int64, desc, vis, defBranch string) error {
	if vis != "private" && vis != "public" {
		return ErrValidation
	}
	_, err := s.DB.Exec(`UPDATE repos SET description=?,visibility=?,default_branch=?,updated_at=datetime('now') WHERE id=?`, clampText(desc, 500), vis, clampText(defBranch, 200), id)
	return err
}
func (s *Store) TouchRepo(id int64) error {
	_, err := s.DB.Exec(`UPDATE repos SET updated_at=datetime('now') WHERE id=?`, id)
	return err
}
func (s *Store) DeleteRepo(id int64) error {
	_, err := s.DB.Exec(`DELETE FROM repos WHERE id=?`, id)
	return err
}
func (s *Store) IsStarred(repoID, userID int64) bool {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM stars WHERE repo_id=? AND user_id=?`, repoID, userID).Scan(&n)
	return n > 0
}
func (s *Store) ToggleStar(repoID, userID int64) (bool, error) {
	if s.IsStarred(repoID, userID) {
		_, err := s.DB.Exec(`DELETE FROM stars WHERE repo_id=? AND user_id=?`, repoID, userID)
		return false, err
	}
	_, err := s.DB.Exec(`INSERT INTO stars(repo_id,user_id) VALUES(?,?)`, repoID, userID)
	return true, err
}
func (s *Store) CollaboratorPerm(repoID, userID int64) string {
	var p string
	_ = s.DB.QueryRow(`SELECT permission FROM collaborators WHERE repo_id=? AND user_id=?`, repoID, userID).Scan(&p)
	return p
}
func (s *Store) AddCollaborator(repoID, userID int64, perm string) error {
	if perm != "write" && perm != "admin" {
		perm = "read"
	}
	_, err := s.DB.Exec(`INSERT INTO collaborators(repo_id,user_id,permission) VALUES(?,?,?) ON CONFLICT(repo_id,user_id) DO UPDATE SET permission=excluded.permission`, repoID, userID, perm)
	return err
}
func (s *Store) RemoveCollaborator(repoID, userID int64) error {
	_, err := s.DB.Exec(`DELETE FROM collaborators WHERE repo_id=? AND user_id=?`, repoID, userID)
	return err
}
func (s *Store) ListCollaborators(repoID int64) ([]*User, []string, error) {
	rows, err := s.DB.Query(`SELECT u.id,u.username,u.email,u.display_name,u.bio,u.pass_hash,u.is_admin,u.can_create_repo,u.created_at,c.permission FROM collaborators c JOIN users u ON u.id=c.user_id WHERE c.repo_id=? ORDER BY u.username LIMIT 200`, repoID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var users []*User
	var perms []string
	for rows.Next() {
		u := &User{}
		var ia, cc int
		var c, perm string
		if err := rows.Scan(&u.ID, &u.Username, &u.Email, &u.DisplayName, &u.Bio, &u.PassHash, &ia, &cc, &c, &perm); err != nil {
			return nil, nil, err
		}
		u.IsAdmin, u.CanCreateRepo, u.CreatedAt = ia == 1, cc == 1, parseTime(c)
		users = append(users, u)
		perms = append(perms, perm)
	}
	return users, perms, rows.Err()
}

// permissions
func (s *Store) CanRead(repo *Repo, user *User) bool {
	if repo.Visibility == "public" {
		return true
	}
	if user == nil {
		return false
	}
	if user.IsAdmin {
		return true
	}
	if repo.OwnerKind == "user" && repo.OwnerID == user.ID {
		return true
	}
	if repo.OwnerKind == "org" && s.OrgRole(repo.OwnerID, user.ID) != "" {
		return true
	}
	return s.CollaboratorPerm(repo.ID, user.ID) != ""
}
func (s *Store) CanWrite(repo *Repo, user *User) bool {
	if user == nil {
		return false
	}
	if user.IsAdmin {
		return true
	}
	if repo.OwnerKind == "user" && repo.OwnerID == user.ID {
		return true
	}
	if repo.OwnerKind == "org" && s.OrgRole(repo.OwnerID, user.ID) == "admin" {
		return true
	}
	p := s.CollaboratorPerm(repo.ID, user.ID)
	return p == "write" || p == "admin"
}
func (s *Store) CanAdmin(repo *Repo, user *User) bool {
	if user == nil {
		return false
	}
	if user.IsAdmin {
		return true
	}
	if repo.OwnerKind == "user" && repo.OwnerID == user.ID {
		return true
	}
	if repo.OwnerKind == "org" && s.OrgRole(repo.OwnerID, user.ID) == "admin" {
		return true
	}
	return s.CollaboratorPerm(repo.ID, user.ID) == "admin"
}

// ---------- issues / comments ----------

func (s *Store) CreateIssue(repoID, authorID int64, title, body string) (*Issue, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var num int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(number),0)+1 FROM issues WHERE repo_id=?`, repoID).Scan(&num); err != nil {
		return nil, err
	}
	res, err := tx.Exec(`INSERT INTO issues(repo_id,number,author_id,title,body) VALUES(?,?,?,?,?)`, repoID, num, authorID, clampText(title, 200), clampText(body, 65536))
	if err != nil {
		return nil, err
	}
	_, _ = res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.IssueByNumber(repoID, num)
}
func (s *Store) IssueByNumber(repoID, num int64) (*Issue, error) {
	i := &Issue{RepoID: repoID}
	var c, u string
	err := s.DB.QueryRow(`SELECT i.id,i.number,i.author_id,COALESCE(us.username,''),i.title,i.body,i.state,i.created_at,i.updated_at FROM issues i LEFT JOIN users us ON us.id=i.author_id WHERE i.repo_id=? AND i.number=?`, repoID, num).
		Scan(&i.ID, &i.Number, &i.AuthorID, &i.Author, &i.Title, &i.Body, &i.State, &c, &u)
	if err != nil {
		return nil, ErrNotFound
	}
	i.CreatedAt, i.UpdatedAt = parseTime(c), parseTime(u)
	return i, nil
}
func (s *Store) ListIssues(repoID int64, state string) ([]*Issue, error) {
	// List view omits body (detail view fetches it) to keep heap bounded.
	q := `SELECT i.id,i.repo_id,i.number,i.author_id,COALESCE(us.username,''),i.title,'',i.state,i.created_at,i.updated_at FROM issues i LEFT JOIN users us ON us.id=i.author_id WHERE i.repo_id=?`
	args := []any{repoID}
	if state == "open" || state == "closed" {
		q += ` AND i.state=?`
		args = append(args, state)
	}
	q += ` ORDER BY i.number DESC LIMIT 200`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Issue
	for rows.Next() {
		i := &Issue{}
		var c, u string
		if err := rows.Scan(&i.ID, &i.RepoID, &i.Number, &i.AuthorID, &i.Author, &i.Title, &i.Body, &i.State, &c, &u); err != nil {
			return nil, err
		}
		i.CreatedAt, i.UpdatedAt = parseTime(c), parseTime(u)
		out = append(out, i)
	}
	return out, rows.Err()
}
func (s *Store) SetIssueState(id int64, state string) error {
	_, err := s.DB.Exec(`UPDATE issues SET state=?,updated_at=datetime('now') WHERE id=?`, state, id)
	return err
}
func (s *Store) CreateComment(targetType string, targetID, authorID int64, body string) error {
	_, err := s.DB.Exec(`INSERT INTO comments(target_type,target_id,author_id,body) VALUES(?,?,?,?)`, targetType, targetID, authorID, clampText(body, 65536))
	return err
}
func (s *Store) ListComments(targetType string, targetID int64) ([]*Comment, error) {
	rows, err := s.DB.Query(`SELECT c.id,c.target_type,c.target_id,c.author_id,COALESCE(u.username,''),c.body,c.created_at FROM comments c LEFT JOIN users u ON u.id=c.author_id WHERE c.target_type=? AND c.target_id=? ORDER BY c.id LIMIT 500`, targetType, targetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Comment
	for rows.Next() {
		c := &Comment{}
		var ts string
		if err := rows.Scan(&c.ID, &c.TargetType, &c.TargetID, &c.AuthorID, &c.Author, &c.Body, &ts); err != nil {
			return nil, err
		}
		c.CreatedAt = parseTime(ts)
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- pulls ----------

func (s *Store) CreatePull(repoID, sourceRepoID int64, sourceBranch, targetBranch string, authorID int64, title, body string) (*Pull, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var num int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(number),0)+1 FROM pulls WHERE repo_id=?`, repoID).Scan(&num); err != nil {
		return nil, err
	}
	res, err := tx.Exec(`INSERT INTO pulls(repo_id,number,source_repo_id,source_branch,target_branch,author_id,title,body) VALUES(?,?,?,?,?,?,?,?)`,
		repoID, num, sourceRepoID, sourceBranch, targetBranch, authorID, clampText(title, 200), clampText(body, 65536))
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	p, err := s.PullByNumber(repoID, num)
	_ = id
	return p, err
}

const pullCols = `p.id,p.repo_id,p.number,p.source_repo_id,
 CASE WHEN p.source_repo_id=p.repo_id THEN '' ELSE COALESCE(su.username,so.name,'') END,
 COALESCE(sr.name,''),p.source_branch,p.target_branch,p.author_id,COALESCE(au.username,''),p.title,p.body,p.state,p.merged_by,p.merged_at,p.merge_commit,p.created_at,p.updated_at`

const pullJoin = ` FROM pulls p
 LEFT JOIN repos sr ON sr.id=p.source_repo_id
 LEFT JOIN users su ON sr.owner_kind='user' AND su.id=sr.owner_id
 LEFT JOIN orgs so ON sr.owner_kind='org' AND so.id=sr.owner_id
 LEFT JOIN users au ON au.id=p.author_id`

func scanPull(sc interface{ Scan(...any) error }) (*Pull, error) {
	p := &Pull{}
	var mergedAt sql.NullString
	var c, u string
	if err := sc.Scan(&p.ID, &p.RepoID, &p.Number, &p.SourceRepoID, &p.SourceOwner, &p.SourceName, &p.SourceBranch, &p.TargetBranch, &p.AuthorID, &p.Author, &p.Title, &p.Body, &p.State, &p.MergedBy, &mergedAt, &p.MergeCommit, &c, &u); err != nil {
		return nil, err
	}
	p.CreatedAt, p.UpdatedAt = parseTime(c), parseTime(u)
	if mergedAt.Valid && mergedAt.String != "" {
		t := parseTime(mergedAt.String)
		p.MergedAt = &t
	}
	if p.SourceOwner == "" {
		p.SourceOwner = "" // same repo; web fills from target repo
	}
	return p, nil
}
func (s *Store) PullByNumber(repoID, num int64) (*Pull, error) {
	p, err := scanPull(s.DB.QueryRow(`SELECT `+pullCols+pullJoin+` WHERE p.repo_id=? AND p.number=?`, repoID, num))
	if err != nil {
		return nil, ErrNotFound
	}
	return p, nil
}
func (s *Store) PullByID(id int64) (*Pull, error) {
	p, err := scanPull(s.DB.QueryRow(`SELECT `+pullCols+pullJoin+` WHERE p.id=?`, id))
	if err != nil {
		return nil, ErrNotFound
	}
	return p, nil
}
func (s *Store) ListPulls(repoID int64, state string) ([]*Pull, error) {
	// List view omits body (detail view fetches it via PullByNumber).
	cols := strings.Replace(pullCols, "p.body", "''", 1)
	q := `SELECT ` + cols + pullJoin + ` WHERE p.repo_id=?`
	args := []any{repoID}
	if state != "" && state != "all" {
		q += ` AND p.state=?`
		args = append(args, state)
	}
	q += ` ORDER BY p.number DESC LIMIT 200`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Pull
	for rows.Next() {
		p, err := scanPull(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
func (s *Store) SetPullState(id int64, state string) error {
	_, err := s.DB.Exec(`UPDATE pulls SET state=?,updated_at=datetime('now') WHERE id=?`, state, id)
	return err
}
func (s *Store) HasOpenPull(repoID, sourceRepoID int64, sourceBranch, targetBranch string) bool {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM pulls WHERE repo_id=? AND source_repo_id=? AND source_branch=? AND target_branch=? AND state='open'`, repoID, sourceRepoID, sourceBranch, targetBranch).Scan(&n)
	return n > 0
}
func (s *Store) HasOpenPullForBranch(repoID int64, branch string, asSourceRepo bool) bool {
	var n int
	if asSourceRepo {
		_ = s.DB.QueryRow(`SELECT COUNT(*) FROM pulls WHERE source_repo_id=? AND source_branch=? AND state='open'`, repoID, branch).Scan(&n)
	} else {
		_ = s.DB.QueryRow(`SELECT COUNT(*) FROM pulls WHERE repo_id=? AND target_branch=? AND state='open'`, repoID, branch).Scan(&n)
	}
	return n > 0
}
func (s *Store) IssueCounts(repoID int64) (open, closed int) {
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM issues WHERE repo_id=? AND state='open'`, repoID).Scan(&open)
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM issues WHERE repo_id=? AND state='closed'`, repoID).Scan(&closed)
	return
}

func (s *Store) SetPullMerged(id, mergedBy int64, commit string) error {
	_, err := s.DB.Exec(`UPDATE pulls SET state='merged',merged_by=?,merge_commit=?,merged_at=datetime('now'),updated_at=datetime('now') WHERE id=?`, mergedBy, commit, id)
	return err
}

// ---------- releases / webhooks ----------

func (s *Store) CreateRelease(repoID, authorID int64, tag, name, notes string) (*Release, error) {
	res, err := s.DB.Exec(`INSERT INTO releases(repo_id,tag,name,notes,author_id) VALUES(?,?,?,?,?)`, repoID, clampText(tag, 255), clampText(name, 200), clampText(notes, 65536), authorID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	var c string
	r := &Release{ID: id, RepoID: repoID, Tag: tag, Name: name, Notes: notes, AuthorID: authorID}
	_ = s.DB.QueryRow(`SELECT created_at FROM releases WHERE id=?`, id).Scan(&c)
	r.CreatedAt = parseTime(c)
	return r, nil
}
func (s *Store) ListReleases(repoID int64) ([]*Release, error) {
	rows, err := s.DB.Query(`SELECT r.id,r.repo_id,r.tag,r.name,r.notes,r.author_id,COALESCE(u.username,''),r.created_at FROM releases r LEFT JOIN users u ON u.id=r.author_id WHERE r.repo_id=? ORDER BY r.id DESC LIMIT 100`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Release
	for rows.Next() {
		r := &Release{}
		var c string
		if err := rows.Scan(&r.ID, &r.RepoID, &r.Tag, &r.Name, &r.Notes, &r.AuthorID, &r.Author, &c); err != nil {
			return nil, err
		}
		r.CreatedAt = parseTime(c)
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) DeleteRelease(repoID int64, tag string) error {
	_, err := s.DB.Exec(`DELETE FROM releases WHERE repo_id=? AND tag=?`, repoID, tag)
	return err
}
func (s *Store) CreateWebhook(repoID int64, url, secret, events string) error {
	_, err := s.DB.Exec(`INSERT INTO webhooks(repo_id,url,secret,events) VALUES(?,?,?,?)`, repoID, clampText(url, 2000), clampText(secret, 500), clampText(events, 500))
	return err
}
func (s *Store) ListWebhooks(repoID int64) ([]*Webhook, error) {
	rows, err := s.DB.Query(`SELECT id,repo_id,url,secret,events,active,created_at FROM webhooks WHERE repo_id=? ORDER BY id DESC LIMIT 100`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Webhook{}
	for rows.Next() {
		w := &Webhook{}
		var act int
		var c string
		if err := rows.Scan(&w.ID, &w.RepoID, &w.URL, &w.Secret, &w.Events, &act, &c); err != nil {
			return nil, err
		}
		w.Active = act == 1
		w.CreatedAt = parseTime(c)
		out = append(out, w)
	}
	return out, rows.Err()
}
func (s *Store) DeleteWebhook(repoID, id int64) error {
	_, err := s.DB.Exec(`DELETE FROM webhooks WHERE id=? AND repo_id=?`, id, repoID)
	return err
}
func (s *Store) RepoCountForOrg(orgID int64) int {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM repos WHERE owner_kind='org' AND owner_id=?`, orgID).Scan(&n)
	return n
}

func (s *Store) RepoCountForUser(userID int64) int {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM repos WHERE owner_kind='user' AND owner_id=?`, userID).Scan(&n)
	return n
}

func (s *Store) RepoStats() (users, repos int) {
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users)
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM repos`).Scan(&repos)
	return
}
func (s *Store) SearchUsers(q string, limit int) ([]*User, error) {
	limit = clampLimit(limit, 20, 100)
	rows, err := s.DB.Query(`SELECT `+userCols+` FROM users WHERE username LIKE ? ORDER BY username LIMIT ?`, "%"+q+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
