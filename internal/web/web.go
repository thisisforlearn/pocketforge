package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"pocketforge/internal/markdown"
	"pocketforge/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

//go:embed static/style.css
var staticCSS []byte

type Config struct {
	SiteName           string
	DataDir            string
	ReposDir           string
	Version            string
	MaxPushBytes       int64
	PushChunkBytes     int64
	PartBytes          int64
	DirectPushMaxBytes int64 // below this (Content-Length known) stream direct to git; 0 = 8MiB default
}

type Server struct {
	cfg    Config
	store  *store.Store
	tpl    *template.Template
	secret []byte

	mu         sync.Mutex
	loginTry   map[string][]time.Time
	gitSem     chan struct{}
	mergeLocks sync.Map // repoID -> *sync.Mutex
}

func (s *Server) gitAcquire() bool {
	select {
	case s.gitSem <- struct{}{}:
		return true
	default:
		return false
	}
}

// gitAcquireWait queues briefly for a git slot instead of instant 503
// (a git client treats 503 as fatal; a short wait lets a finishing clone free up).
func (s *Server) gitAcquireWait(r *http.Request) bool {
	if s.gitAcquire() {
		return true
	}
	t := time.NewTimer(15 * time.Second)
	defer t.Stop()
	select {
	case s.gitSem <- struct{}{}:
		return true
	case <-t.C:
		return false
	case <-r.Context().Done():
		return false
	}
}
func (s *Server) gitRelease() { <-s.gitSem }

func (s *Server) repoMergeLock(repoID int64) *sync.Mutex {
	m, _ := s.mergeLocks.LoadOrStore(repoID, &sync.Mutex{})
	return m.(*sync.Mutex)
}

func New(cfg Config, st *store.Store) (*Server, error) {
	if cfg.SiteName == "" {
		cfg.SiteName = "PocketForge"
	}
	if cfg.MaxPushBytes <= 0 {
		cfg.MaxPushBytes = 1024 << 20
	}
	if cfg.PushChunkBytes <= 0 {
		cfg.PushChunkBytes = 90 << 20
	}
	if cfg.PartBytes <= 0 {
		cfg.PartBytes = 40 << 20
	}
	if cfg.DirectPushMaxBytes <= 0 {
		cfg.DirectPushMaxBytes = 8 << 20
	}
	funcs := template.FuncMap{
		"md": func(s string) template.HTML {
			return template.HTML(markdown.Render(s))
		},
		"date": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.Format("Jan 2, 2006")
		},
		"datetime": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.Format("Jan 2, 2006 15:04")
		},
		"bytes": func(n int64) string {
			if n < 0 {
				return "—"
			}
			switch {
			case n < 1024:
				return fmt.Sprintf("%d B", n)
			case n < 1024*1024:
				return fmt.Sprintf("%.1f KB", float64(n)/1024)
			case n < 1024*1024*1024:
				return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
			default:
				return fmt.Sprintf("%.2f GB", float64(n)/(1024*1024*1024))
			}
		},
		"sha7": func(s string) string {
			if len(s) > 7 {
				return s[:7]
			}
			return s
		},
		"add": func(a, b int) int { return a + b },
		"inc": func(a int) int { return a + 1 },
		"dec": func(a int) int { return a - 1 },
		"initial": func(s string) string {
			if s == "" {
				return "?"
			}
			return strings.ToUpper(s[:1])
		},
		"pathEscape": func(s string) string {
			// Escape each segment (preserving '/') so '#', '?', spaces and
			// unicode in branch/tag/file names survive in hrefs.
			parts := strings.Split(s, "/")
			for i, p := range parts {
				parts[i] = url.PathEscape(p)
			}
			return strings.Join(parts, "/")
		},
		"split": func(s, sep string) []string { return strings.Split(s, sep) },
		"splitPath": func(s string) []string {
			if s == "" {
				return nil
			}
			return strings.Split(s, "/")
		},
		"splitLines": func(s string) []string { return strings.Split(s, "\n") },
		"diffClass": func(line string) string {
			switch {
			case strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---"):
				return "hunk"
			case strings.HasPrefix(line, "+"):
				return "add"
			case strings.HasPrefix(line, "-"):
				return "del"
			case strings.HasPrefix(line, "@@"):
				return "hunk"
			default:
				return ""
			}
		},
	}
	tpl, err := template.New("").Funcs(funcs).ParseFS(templatesFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	// Server secret: binds CSRF tokens to sessions. Fail closed on RNG/IO errors.
	secretPath := filepath.Join(cfg.DataDir, ".secret")
	var secret []byte
	if existing, err := os.ReadFile(secretPath); err == nil && len(existing) >= 32 {
		if decoded, err := hex.DecodeString(string(existing)); err == nil && len(decoded) >= 16 {
			secret = decoded
		}
	}
	if secret == nil {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, fmt.Errorf("secret rng: %w", err)
		}
		secret = b
		if err := os.WriteFile(secretPath, []byte(hex.EncodeToString(b)), 0o600); err != nil {
			return nil, fmt.Errorf("write secret: %w", err)
		}
	}
	s := &Server{cfg: cfg, store: st, tpl: tpl, secret: secret, loginTry: map[string][]time.Time{}, gitSem: make(chan struct{}, 2)}
	// Startup sweep (age-gated >1h so a second instance sharing the data
	// dir never loses LIVE spools/clones underneath active writers).
	sweepOld := func(dir string, prefix string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if prefix != "" && !strings.HasPrefix(e.Name(), prefix) {
				continue
			}
			info, err := e.Info()
			if err != nil || time.Since(info.ModTime()) < time.Hour {
				continue
			}
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
	sweepOld(cfg.DataDir, "push-")
	sweepOld(filepath.Join(cfg.ReposDir, "tmp"), "")
	return s, nil
}

func (s *Server) BarePath(repo *store.Repo) string {
	return filepath.Join(s.cfg.ReposDir, fmt.Sprintf("%d.git", repo.ID))
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic %s %s: %v", r.Method, r.URL.Path, rec)
				http.Error(w, "internal error", 500)
			}
		}()
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; img-src 'self' data: https:; frame-ancestors 'none'")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		s.route(w, r)
	})
}

// ---------- common helpers ----------

func (s *Server) currentUser(r *http.Request) *store.User {
	tok, ok := singleCookie(r, "pf_session")
	if !ok || tok == "" {
		return nil
	}
	u, err := s.store.SessionUser(tok)
	if err != nil {
		return nil
	}
	return u
}

func (s *Server) apiUser(r *http.Request) *store.User {
	if u := s.currentUser(r); u != nil {
		return u
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if u, err := s.store.TokenUser(tok); err == nil {
			return u
		}
	}
	if u, _, ok := r.BasicAuth(); ok {
		_ = u
	}
	return nil
}

func reqSecure(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// X-Forwarded-Proto is only honoured behind a trusted proxy you control.
	if os.Getenv("POCKETFORGE_TRUST_PROXY") == "1" {
		return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	}
	return false
}

// singleCookie returns the value only when exactly one cookie of that name
// is present (duplicate-cookie tossing / session fixation defence).
func singleCookie(r *http.Request, name string) (string, bool) {
	n := 0
	v := ""
	for _, c := range r.Cookies() {
		if c.Name == name {
			n++
			v = c.Value
		}
	}
	return v, n == 1
}

func (s *Server) sessionCSRF(sess string) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte("csrf:" + sess))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) string {
	// Logged-in: token is HMAC-bound to the session (rotates on login/logout,
	// cannot be planted via a sibling-subdomain cookie). Anonymous: random
	// double-submit cookie.
	if tok, ok := singleCookie(r, "pf_session"); ok && tok != "" {
		return s.sessionCSRF(tok)
	}
	if c, err := r.Cookie("pf_csrf"); err == nil && c.Value != "" {
		return c.Value
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		log.Printf("csrf rng failed")
		return ""
	}
	v := hex.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{Name: "pf_csrf", Value: v, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: reqSecure(r)})
	return v
}

func (s *Server) checkCSRF(w http.ResponseWriter, r *http.Request) bool {
	var expected string
	if tok, ok := singleCookie(r, "pf_session"); ok && tok != "" {
		expected = s.sessionCSRF(tok)
	} else if c, err := r.Cookie("pf_csrf"); err == nil && c.Value != "" {
		expected = c.Value
	}
	if expected == "" {
		http.Error(w, "missing CSRF token", 403)
		return false
	}
	got := r.FormValue("csrf")
	if got == "" || !hmac.Equal([]byte(got), []byte(expected)) {
		http.Error(w, "bad CSRF token", 403)
		return false
	}
	return true
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	data["SiteName"] = s.cfg.SiteName
	data["Version"] = s.cfg.Version
	data["User"] = s.currentUser(r)
	data["CSRF"] = s.csrfToken(w, r)
	if _, ok := data["Title"]; !ok {
		data["Title"] = s.cfg.SiteName
	}
	if _, ok := data["Back"]; !ok {
		data["Back"] = r.URL.Path
	}
	if msg := r.URL.Query().Get("msg"); msg != "" {
		data["Flash"] = msg
	}
	if e := r.URL.Query().Get("err"); e != "" {
		data["Err"] = e
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if name == "settings.html" {
		w.Header().Set("Cache-Control", "no-store")
	}
	if err := s.tpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

func redirect(w http.ResponseWriter, r *http.Request, url string) {
	http.Redirect(w, r, url, http.StatusSeeOther)
}

func (s *Server) requireLogin(w http.ResponseWriter, r *http.Request) *store.User {
	u := s.currentUser(r)
	if u == nil {
		redirect(w, r, "/login?next="+r.URL.Path)
		return nil
	}
	return u
}

func (s *Server) form(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseMultipartForm(8 << 20)
	_ = r.ParseForm()
}

var (
	usernameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{2,31}$`)
	repoNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	tagRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

var reservedNames = map[string]bool{
	"api": true, "static": true, "login": true, "logout": true, "register": true,
	"explore": true, "new": true, "settings": true, "admin": true, "orgs": true,
	"healthz": true, "favicon.ico": true,
}

func validUsername(s string) bool {
	if reservedNames[strings.ToLower(s)] {
		return false
	}
	return usernameRe.MatchString(strings.ToLower(s))
}

// validRefName is a conservative git ref-format check (branch/tag): rejects
// leading "-", "..", "//", trailing "/" or ".", ".lock" components, spaces
// and git's other forbidden characters. Unicode letters are allowed.
func validRefName(s string) bool {
	if s == "" || len(s) > 255 || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "/") {
		return false
	}
	if strings.Contains(s, "..") || strings.Contains(s, "//") || strings.HasSuffix(s, "/") || strings.HasSuffix(s, ".") {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == '~' || r == '^' || r == ':' || r == '?' || r == '*' || r == '[' || r == '\\' {
			return false
		}
	}
	for _, comp := range strings.Split(s, "/") {
		if comp == "" || strings.HasPrefix(comp, ".") || strings.HasSuffix(comp, ".lock") {
			return false
		}
	}
	return true
}

// safeLocalPath validates a user-supplied redirect target (login next, star back).
func safeLocalPath(s, fallback string) string {
	if s == "" || strings.Contains(s, "\\") {
		return fallback
	}
	for _, r := range s {
		if r < ' ' || r == 0x7f {
			return fallback
		}
	}
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return fallback
	}
	if len(s) > 1 && (s[1] == '/' || s[1] == '\\') {
		return fallback
	}
	return s
}
func validRepoName(s string) bool {
	if strings.Contains(s, "..") || strings.HasSuffix(strings.ToLower(s), ".git") {
		return false
	}
	switch strings.ToLower(s) {
	case "api", "static", "login", "logout", "register", "explore", "new", "settings", "admin", "orgs":
		return false
	}
	return repoNameRe.MatchString(s)
}

func cleanSubpath(p string) (string, bool) {
	p = strings.Trim(p, "/")
	if p == "" {
		return "", true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return "", false
		}
	}
	return p, true
}

func (s *Server) loadRepo(w http.ResponseWriter, r *http.Request, owner, name string) (*store.Repo, bool) {
	repo, err := s.store.RepoByOwnerName(owner, name)
	if err != nil {
		http.Error(w, "repository not found", 404)
		return nil, false
	}
	if !s.store.CanRead(repo, s.currentUser(r)) {
		// Try token auth for git-like private access via web too? Keep 404 to avoid leaking.
		if u := s.apiUser(r); u != nil && s.store.CanRead(repo, u) {
			return repo, true
		}
		http.Error(w, "repository not found", 404)
		return nil, false
	}
	return repo, true
}

func (s *Server) rateLimited(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var keep []time.Time
	for _, t := range s.loginTry[key] {
		if now.Sub(t) < 5*time.Minute {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(s.loginTry, key) // evict empty keys so the map can't grow forever
	} else {
		s.loginTry[key] = keep
	}
	return len(keep) >= 20
}
func (s *Server) noteLoginTry(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loginTry[key] = append(s.loginTry[key], time.Now())
	// Opportunistic prune so rotating usernames/IPs can't grow the map forever.
	if len(s.loginTry) > 10000 {
		now := time.Now()
		for k, ts := range s.loginTry {
			alive := false
			for _, t := range ts {
				if now.Sub(t) < 5*time.Minute {
					alive = true
					break
				}
			}
			if !alive {
				delete(s.loginTry, k)
			}
		}
	}
}

// authKey scopes throttling to IP+account (per-IP alone either misses
// distributed guessing or, behind a proxy, locks out everyone).
func authKey(r *http.Request, username string) string {
	return clientIP(r) + "|" + strings.ToLower(strings.TrimSpace(username))
}

func clientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

func (s *Server) setSession(w http.ResponseWriter, r *http.Request, tok string) {
	http.SetCookie(w, &http.Cookie{
		Name: "pf_session", Value: tok, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: 30 * 24 * 3600, Secure: reqSecure(r),
	})
	// rotate anon csrf cookie on login (logged-in CSRF is session-bound anyway)
	b := make([]byte, 16)
	if _, err := rand.Read(b); err == nil {
		http.SetCookie(w, &http.Cookie{Name: "pf_csrf", Value: hex.EncodeToString(b), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: reqSecure(r)})
	}
}

func (s *Server) clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: "pf_session", Value: "", Path: "/", HttpOnly: true, MaxAge: -1})
}

func atoiDefault(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return def
	}
	return n
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
