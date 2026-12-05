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
	SiteName       string
	DataDir        string
	ReposDir       string
	Version        string
	MaxPushBytes   int64
	PushChunkBytes int64
	PartBytes      int64
}

type Server struct {
	cfg   Config
	store *store.Store
	tpl   *template.Template

	mu       sync.Mutex
	loginTry map[string][]time.Time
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
	s := &Server{cfg: cfg, store: st, tpl: tpl, loginTry: map[string][]time.Time{}}
	// secret for signing (csrf double-submit does not need it; kept for future token signing)
	if _, err := os.Stat(filepath.Join(cfg.DataDir, ".secret")); os.IsNotExist(err) {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		_ = os.WriteFile(filepath.Join(cfg.DataDir, ".secret"), []byte(hex.EncodeToString(b)), 0o600)
	}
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
		s.route(w, r)
	})
}

// ---------- common helpers ----------

func (s *Server) currentUser(r *http.Request) *store.User {
	c, err := r.Cookie("pf_session")
	if err != nil || c.Value == "" {
		return nil
	}
	u, err := s.store.SessionUser(c.Value)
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

func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie("pf_csrf"); err == nil && c.Value != "" {
		return c.Value
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	v := hex.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{Name: "pf_csrf", Value: v, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return v
}

func (s *Server) checkCSRF(w http.ResponseWriter, r *http.Request) bool {
	c, err := r.Cookie("pf_csrf")
	if err != nil || c.Value == "" {
		http.Error(w, "missing CSRF cookie", 403)
		return false
	}
	got := r.FormValue("csrf")
	if got == "" || !hmac.Equal([]byte(got), []byte(c.Value)) {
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

func validUsername(s string) bool { return usernameRe.MatchString(strings.ToLower(s)) }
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

func (s *Server) rateLimited(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var keep []time.Time
	for _, t := range s.loginTry[ip] {
		if now.Sub(t) < 5*time.Minute {
			keep = append(keep, t)
		}
	}
	s.loginTry[ip] = keep
	return len(keep) >= 20
}
func (s *Server) noteLoginTry(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loginTry[ip] = append(s.loginTry[ip], time.Now())
}

func clientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

func (s *Server) setSession(w http.ResponseWriter, tok string) {
	secure := false
	// If behind TLS terminator, honour proto header.
	// (Keep simple: set Secure when request was over TLS)
	http.SetCookie(w, &http.Cookie{
		Name: "pf_session", Value: tok, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: 30 * 24 * 3600, Secure: secure,
	})
	// rotate csrf on login
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	http.SetCookie(w, &http.Cookie{Name: "pf_csrf", Value: hex.EncodeToString(b), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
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
