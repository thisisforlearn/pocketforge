package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"pocketforge/internal/chunkstore"
	"pocketforge/internal/gitops"
	"pocketforge/internal/store"
)

// ---------- webhooks ----------

func (s *Server) fireWebhooks(repo *store.Repo, event string, payload map[string]any) {
	hooks, err := s.store.ListWebhooks(repo.ID)
	if err != nil || len(hooks) == 0 {
		return
	}
	body, _ := json.Marshal(payload)
	for _, h := range hooks {
		if !h.Active {
			continue
		}
		ev := strings.TrimSpace(h.Events)
		if ev != "" && ev != "*" && !containsEvent(ev, event) {
			continue
		}
		go s.deliverWebhook(h.URL, h.Secret, event, body)
	}
}

func containsEvent(list, ev string) bool {
	for _, p := range strings.Split(list, ",") {
		if strings.TrimSpace(p) == ev {
			return true
		}
	}
	return false
}

func parseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("webhook URL must be http(s)")
	}
	return u, nil
}

func lookupIPs(host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

var webhookSem = make(chan struct{}, 4)

// ssrfGuardedClient blocks webhook delivery to loopback/private/link-local
// addresses (a repo-admin collaborator must not aim the phone-host at
// 169.254.169.254 or LAN services) and re-validates every redirect hop.
func webhookDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		// IP literal fast path
		if ip := net.ParseIP(host); ip != nil {
			ips = []net.IP{ip}
		} else {
			return nil, err
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no addresses for %s", host)
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	var lastErr error
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
			return nil, fmt.Errorf("webhook target %s is not a public address", host)
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

var webhookClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
		DialContext:         webhookDialContext,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return fmt.Errorf("too many redirects")
		}
		return validateWebhookURL(req.URL.String())
	},
}

func validateWebhookURL(raw string) error {
	u, err := parseURL(raw)
	if err != nil {
		return err
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("missing host")
	}
	ips, err := lookupIPs(host)
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
			return fmt.Errorf("webhook target %s is not a public address", host)
		}
	}
	return nil
}

func (s *Server) deliverWebhook(url, secret, event string, body []byte) {
	// Non-blocking: drop (don't queue unbounded goroutines) when saturated.
	select {
	case webhookSem <- struct{}{}:
	default:
		log.Printf("webhook delivery dropped (saturated)")
		return
	}
	defer func() { <-webhookSem }()
	if err := validateWebhookURL(url); err != nil {
		log.Printf("webhook blocked: %v", err)
		return
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-PocketForge-Event", event)
	if secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	resp, err := webhookClient.Do(req)
	if err != nil {
		log.Printf("webhook delivery failed: %v", err)
		return
	}
	// Bounded discard: a hostile endpoint must not stream GBs into /dev/null time.
	_, _ = io.CopyN(io.Discard, resp.Body, 64<<10)
	resp.Body.Close()
}

// ---------- git smart HTTP ----------

func pktLine(s string) string {
	// length includes the 4 hex digits
	return fmt.Sprintf("%04x%s", len(s)+4, s)
}

func (s *Server) gitAuthUser(r *http.Request) *store.User {
	u, _, _ := s.gitAuth(r)
	return u
}

// gitAuth authenticates mutations/clone via Bearer token or Basic
// (username + token-or-password) ONLY. The browser session cookie is
// deliberately NOT accepted here: session auth on git/API mutations is a
// CSRF-shaped hole (cookies ride along cross-site). Scope: "write" for
// password auth and write tokens, "read" for read-scoped tokens.
func (s *Server) gitAuth(r *http.Request) (*store.User, string, bool) {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if u, scope, err := s.store.TokenAuth(tok); err == nil {
			return u, scope, true
		}
	}
	if username, secret, ok := r.BasicAuth(); ok {
		if u, scope, err := s.store.AuthScopeForGit(username, secret); err == nil {
			return u, scope, true
		}
	}
	return nil, "", false
}

func (s *Server) challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="PocketForge"`)
	http.Error(w, "authentication required", 401)
}

func (s *Server) handleGitHTTP(w http.ResponseWriter, r *http.Request, urlPath string) {
	// /{owner}/{repo}.git/{service...}
	parts := strings.Split(strings.Trim(urlPath, "/"), "/")
	if len(parts) < 3 {
		http.Error(w, "bad git path", 400)
		return
	}
	owner := parts[0]
	repoPart := parts[1] // name.git
	if !strings.HasSuffix(repoPart, ".git") {
		http.Error(w, "bad git path", 400)
		return
	}
	repoName := strings.TrimSuffix(repoPart, ".git")
	svc := strings.Join(parts[2:], "/")

	// Uniform throttle BEFORE repo lookup (no existence oracle via 429-vs-404).
	// Two buckets: per-account (20) and per-IP (100) — rotating usernames
	// must not reset the budget for expensive PBKDF2 guesses.
	if r.Header.Get("Authorization") != "" {
		guessed := ""
		if un, _, ok := r.BasicAuth(); ok {
			guessed = un
		}
		if s.rateLimited(authKey(r, guessed)) || s.rateLimitedMax("ip|"+clientIP(r), 100) {
			http.Error(w, "too many authentication attempts", 429)
			return
		}
	}

	repo, err := s.store.RepoByOwnerName(owner, repoName)
	if err != nil {
		http.Error(w, "repository not found", 404)
		return
	}
	bare := s.BarePath(repo)
	if _, err := os.Stat(bare); err != nil {
		http.Error(w, "repository not found", 404)
		return
	}
	isReceive := svc == "git-receive-pack"
	// Throttle BEFORE paying for authentication: each guess costs a
	// 600k-iteration PBKDF2 on this phone, so the check must come first.
	hasAuthHeader := r.Header.Get("Authorization") != ""
	guessedUser := ""
	if un, _, ok := r.BasicAuth(); ok {
		guessedUser = un
	}
	throttleKey := authKey(r, guessedUser)
	if hasAuthHeader && s.rateLimited(throttleKey) {
		http.Error(w, "too many authentication attempts", 429)
		return
	}
	user, scope, authOK := s.gitAuth(r)
	if hasAuthHeader && user == nil {
		s.noteLoginTry(throttleKey)
		s.noteLoginTry("ip|" + clientIP(r))
	}

	if isReceive {
		if user == nil {
			if hasAuthHeader {
				http.Error(w, "repository not found", 404) // bad creds: no existence oracle
			} else {
				s.challenge(w)
			}
			return
		}
		if scope == "read" {
			http.Error(w, "read-scoped token cannot push", 403)
			return
		}
		if !s.store.CanWrite(repo, user) {
			if !s.store.CanRead(repo, user) {
				http.Error(w, "repository not found", 404)
				return
			}
			http.Error(w, "forbidden: push permission required", 403)
			return
		}
	} else {
		// read/clone: private needs auth+read, public open
		if repo.Visibility == "private" {
			if user == nil {
				if hasAuthHeader {
					http.Error(w, "repository not found", 404)
				} else {
					s.challenge(w)
				}
				return
			}
			if !s.store.CanRead(repo, user) {
				http.Error(w, "repository not found", 404)
				return
			}
		}
	}
	_ = authOK

	// Global git-job semaphore: protects the phone from fork/CPU bombs.
	// Brief queue (15s) instead of instant 503 so a finishing job frees up.
	// info/refs advertisement is cheap and exempt (discovery must not starve).
	// Pushes may spill into one reserved receive slot (see acquireForGit).
	if svc != "info/refs" {
		ch, ok := s.acquireForGit(r, isReceive)
		if !ok {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "server busy, retry shortly", 503)
			return
		}
		defer func() { <-ch }()
	}

	// dispatch by service
	switch {
	case svc == "info/refs":
		service := r.URL.Query().Get("service")
		if service != "git-upload-pack" && service != "git-receive-pack" {
			// dumb fallback: tell client smart is required for pushes; clones may fall back — serve via http-backend would be needed. Return 400 with hint.
			http.Error(w, "smart HTTP only: ?service=git-upload-pack required", 400)
			return
		}
		if service == "git-receive-pack" && (user == nil || scope == "read" || !s.store.CanWrite(repo, user)) {
			s.challenge(w)
			return
		}
		cmdName := "upload-pack"
		if service == "git-receive-pack" {
			cmdName = "receive-pack"
		}
		w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, pktLine("# service="+service+"\n"))
		_, _ = io.WriteString(w, "0000")
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", cmdName, "--stateless-rpc", "--advertise-refs", bare)
		cmd.Env = gitExecEnv(r)
		cmd.Stdin = r.Body
		cmd.Stdout = w
		errb := &cappedBuffer{max: 256 << 10}
		cmd.Stderr = errb
		if err := cmd.Run(); err != nil {
			log.Printf("git %s advertise %s/%s failed: %v %s", cmdName, owner, repoName, err, truncTail(errb.String(), 2048))
		}
	case svc == "git-upload-pack":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", "upload-pack", "--stateless-rpc", bare)
		cmd.Env = gitExecEnv(r)
		cmd.Stdin = r.Body
		cmd.Stdout = w
		errb := &cappedBuffer{max: 256 << 10}
		cmd.Stderr = errb
		if err := cmd.Run(); err != nil {
			log.Printf("git upload-pack %s/%s failed: %v %s", owner, repoName, err, truncTail(errb.String(), 2048))
		}
	case svc == "git-receive-pack":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		s.handleReceivePack(w, r, repo, user, bare)
	default:
		http.Error(w, "unknown git service", 404)
	}
}

func gitExecEnv(r *http.Request) []string {
	env := os.Environ()
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if proto := r.Header.Get("Git-Protocol"); proto != "" {
		env = append(env, "GIT_PROTOCOL="+proto)
	}
	return env
}

// cappedBuffer retains at most max bytes (draining the rest) so a chatty
// git child can never balloon server memory via stderr capture.
type cappedBuffer struct {
	buf []byte
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if len(b.buf) < b.max {
		room := b.max - len(b.buf)
		if len(p) > room {
			b.buf = append(b.buf, p[:room]...)
		} else {
			b.buf = append(b.buf, p...)
		}
	}
	return len(p), nil
}
func (b *cappedBuffer) String() string { return string(b.buf) }
func (b *cappedBuffer) Len() int       { return len(b.buf) }

type countingReader struct {
	r     io.Reader
	n     int64
	limit int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.limit > 0 && c.n > c.limit {
		return n, fmt.Errorf("push exceeds maximum size (%d bytes)", c.limit)
	}
	return n, err
}

func (s *Server) handleReceivePack(w http.ResponseWriter, r *http.Request, repo *store.Repo, user *store.User, bare string) {
	// Early reject on declared size before reading a single byte to flash.
	if r.ContentLength > s.cfg.MaxPushBytes {
		http.Error(w, fmt.Sprintf("push exceeds maximum size (%dMB)", s.cfg.MaxPushBytes>>20), 413)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	// Watchdog FIRST: closing the body unblocks both the RAM probe and the
	// later spool read when the deadline expires (a trickle must not pin
	// the handler + a semaphore slot forever).
	go func() {
		<-ctx.Done()
		_ = r.Body.Close()
	}()

	// Small pushes (default <8MiB) stream straight into git: no disk spool,
	// no 2x flash writes for the common case. Unknown-length (chunked)
	// bodies are probed in RAM up to the direct threshold first.
	directMax := s.cfg.DirectPushMaxBytes
	var spoolSrc io.Reader = r.Body
	isDirect := false
	var directReader io.Reader
	if r.ContentLength >= 0 && r.ContentLength < directMax {
		isDirect = true
		directReader = r.Body
	} else if r.ContentLength < 0 {
		probe, _ := io.ReadAll(io.LimitReader(r.Body, directMax+1))
		if int64(len(probe)) <= directMax {
			isDirect = true
			directReader = bytes.NewReader(probe)
		} else {
			spoolSrc = io.MultiReader(bytes.NewReader(probe), r.Body)
		}
	}
	if isDirect {
		cr := &countingReader{r: directReader, limit: s.cfg.MaxPushBytes}
		w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		cmd := exec.CommandContext(ctx, "git", "receive-pack", "--stateless-rpc", bare)
		cmd.Env = gitExecEnv(r)
		cmd.Stdin = cr
		cmd.Stdout = w
		errb := &cappedBuffer{max: 256 << 10}
		cmd.Stderr = errb
		if runErr := cmd.Run(); runErr != nil {
			log.Printf("receive-pack %s/%s (direct) failed: %v %s", repo.OwnerName, repo.Name, runErr, truncTail(errb.String(), 2048))
			return
		}
		log.Printf("push %s/%s: %d bytes streamed direct", repo.OwnerName, repo.Name, cr.n)
		s.afterPush(repo, user, bare, cr.n, false, 1)
		return
	}

	// Large / unknown-size pushes: spool to disk in <=40MB parts first.
	// If >90MB it is "split into n parts under 40MB each" (chunked=true);
	// git still receives one logical pack via concatenated parts — the git
	// wire protocol cannot split one pack across multiple pushes.
	spoolDirParent := s.cfg.DataDir
	_ = os.MkdirAll(spoolDirParent, 0o755)
	spool, err := chunkstore.SpoolReader(spoolSrc, chunkstore.Options{
		ThresholdBytes: s.cfg.PushChunkBytes,
		PartSize:       s.cfg.PartBytes,
		MaxBytes:       s.cfg.MaxPushBytes,
		Dir:            spoolDirParent,
		Progress: func(written int64, part int) {
			if written >= (16 << 20) { // progress bar for long pushes, <=1 line per part at 40MB parts
				log.Printf("push %s/%s spool %s part=%d written=%dMB", repo.OwnerName, repo.Name,
					chunkstore.ProgressBar(written, written, 24), part, written>>20)
			}
		},
	})
	if err != nil {
		log.Printf("push spool failed %s/%s: %v", repo.OwnerName, repo.Name, err)
		http.Error(w, "push failed", 413)
		return
	}
	defer func() {
		if err := spool.Cleanup(); err != nil {
			log.Printf("spool cleanup failed: %v", err)
		}
	}()

	if spool.Chunked {
		log.Printf("push %s/%s: %d bytes split into %d parts of <=%dMB (threshold %dMB)",
			repo.OwnerName, repo.Name, spool.Size, len(spool.Parts), s.cfg.PartBytes>>20, s.cfg.PushChunkBytes>>20)
	}

	reader, err := spool.Reader()
	if err != nil {
		http.Error(w, "push spool read failed", 500)
		return
	}
	defer reader.Close()

	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	cmd := exec.CommandContext(ctx, "git", "receive-pack", "--stateless-rpc", bare)
	cmd.Env = gitExecEnv(r)
	cmd.Stdin = reader
	cmd.Stdout = w
	errb := &cappedBuffer{max: 256 << 10}
	cmd.Stderr = errb
	runErr := cmd.Run()
	if errb.Len() > 0 {
		log.Printf("receive-pack %s/%s stderr: %s", repo.OwnerName, repo.Name, truncTail(errb.String(), 2048))
	}
	if runErr != nil {
		log.Printf("receive-pack %s/%s failed: %v", repo.OwnerName, repo.Name, runErr)
		return
	}
	s.afterPush(repo, user, bare, spool.Size, spool.Chunked, len(spool.Parts))
}

func truncTail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func (s *Server) afterPush(repo *store.Repo, user *store.User, bare string, size int64, chunked bool, parts int) {
	_ = s.store.TouchRepo(repo.ID)
	if !gitops.IsEmpty(bare) && !gitops.RefExists(bare, "refs/heads/"+repo.DefaultBranch) {
		if branches, _ := gitops.ListBranches(bare); len(branches) > 0 {
			_ = gitops.SetHead(bare, branches[0].Name)
			_ = s.store.UpdateRepo(repo.ID, repo.Description, repo.Visibility, branches[0].Name)
		}
	}
	s.fireWebhooks(repo, "push", map[string]any{
		"event": "push", "repo": repo.OwnerName + "/" + repo.Name, "pusher": user.Username,
		"size": size, "chunked": chunked, "parts": parts,
	})
}

// ---------- JSON API ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func repoJSON(rp *store.Repo) map[string]any {
	m := map[string]any{
		"id": rp.ID, "owner": rp.OwnerName, "name": rp.Name, "full_name": rp.OwnerName + "/" + rp.Name,
		"description": rp.Description, "visibility": rp.Visibility, "default_branch": rp.DefaultBranch,
		"stars": rp.StarCount, "forks": rp.ForkCount, "fork": rp.ForkedFromID != nil,
		"created_at": rp.CreatedAt.Format(time.RFC3339), "updated_at": rp.UpdatedAt.Format(time.RFC3339),
	}
	return m
}

func (s *Server) routeAPI(w http.ResponseWriter, r *http.Request, path string) {
	trimmed := strings.Trim(path, "/")
	parts := strings.Split(trimmed, "/") // api, ...
	if len(parts) == 2 && parts[1] == "health" {
		// No unauthenticated counts/version fingerprint beyond status+site.
		writeJSON(w, 200, map[string]any{"status": "ok", "site": s.cfg.SiteName})
		return
	}
	if len(parts) == 2 && parts[1] == "repos" {
		switch r.Method {
		case http.MethodGet:
			q := r.URL.Query().Get("q")
			var repos []*store.Repo
			if q != "" {
				repos, _ = s.store.SearchRepos(q, 100)
			} else {
				repos, _ = s.store.ListPublicRepos(100)
			}
			out := []map[string]any{}
			for _, rp := range repos {
				out = append(out, repoJSON(rp))
			}
			writeJSON(w, 200, map[string]any{"repos": out})
			return
		case http.MethodPost:
			if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				writeJSON(w, 415, map[string]any{"error": "Content-Type must be application/json"})
				return
			}
			// Mutations require token/Basic auth (never the session cookie).
			u, scope, _ := s.gitAuth(r)
			if u == nil {
				writeJSON(w, 401, map[string]any{"error": "authentication required (use a personal access token)"})
				return
			}
			if scope == "read" {
				writeJSON(w, 403, map[string]any{"error": "read-scoped token cannot create repositories"})
				return
			}
			var body struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Visibility  string `json:"visibility"`
				Initialize  bool   `json:"initialize"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || !validRepoName(body.Name) {
				writeJSON(w, 400, map[string]any{"error": "invalid name"})
				return
			}
			if !s.canCreateRepoFor(u, "user", u.ID) {
				writeJSON(w, 403, map[string]any{"error": "repo creation not authorized"})
				return
			}
			if s.store.RepoCountForUser(u.ID) >= 500 {
				writeJSON(w, 403, map[string]any{"error": "repository limit (500) reached"})
				return
			}
			repo, err := s.store.CreateRepo("user", u.ID, body.Name, body.Description, body.Visibility, nil)
			if err != nil {
				writeJSON(w, 409, map[string]any{"error": "name taken"})
				return
			}
			if err := gitops.InitBare(s.BarePath(repo)); err != nil {
				_ = s.store.DeleteRepo(repo.ID)
				writeJSON(w, 500, map[string]any{"error": "git init failed"})
				return
			}
			if body.Initialize {
				email := u.Email
				if email == "" {
					email = u.Username + "@pocketforge.local"
				}
				_ = gitops.CreateInitialCommit(s.BarePath(repo), repo.Name, body.Description, u.Username, email)
			}
			writeJSON(w, 201, repoJSON(repo))
			return
		}
	}
	if len(parts) == 4 && parts[1] == "repos" {
		repo, err := s.store.RepoByOwnerName(parts[2], parts[3])
		if err != nil {
			writeJSON(w, 404, map[string]any{"error": "not found"})
			return
		}
		u := s.apiUser(r)
		if u == nil {
			u = s.gitAuthUser(r)
		}
		if !s.store.CanRead(repo, u) {
			writeJSON(w, 404, map[string]any{"error": "not found"})
			return
		}
		writeJSON(w, 200, repoJSON(repo))
		return
	}
	if len(parts) == 2 && parts[1] == "search" {
		q := r.URL.Query().Get("q")
		repos, _ := s.store.SearchRepos(q, 50)
		users, _ := s.store.SearchUsers(q, 20)
		outR := []map[string]any{}
		for _, rp := range repos {
			outR = append(outR, repoJSON(rp))
		}
		outU := []map[string]any{}
		for _, usr := range users {
			outU = append(outU, map[string]any{"username": usr.Username, "display_name": usr.DisplayName})
		}
		writeJSON(w, 200, map[string]any{"repos": outR, "users": outU})
		return
	}
	writeJSON(w, 404, map[string]any{"error": "not found"})
}
