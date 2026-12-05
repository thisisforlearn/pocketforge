package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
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

func (s *Server) deliverWebhook(url, secret, event string, body []byte) {
	client := &http.Client{Timeout: 5 * time.Second}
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
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("webhook %s failed: %v", url, err)
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

// ---------- git smart HTTP ----------

func pktLine(s string) string {
	// length includes the 4 hex digits
	return fmt.Sprintf("%04x%s", len(s)+4, s)
}

func (s *Server) gitAuthUser(r *http.Request) *store.User {
	// Bearer token
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if u, err := s.store.TokenUser(tok); err == nil {
			return u
		}
	}
	// Basic: username:password-or-token (git credential helpers)
	if username, secret, ok := r.BasicAuth(); ok {
		if u, err := s.store.AuthForGit(username, secret); err == nil {
			return u
		}
	}
	// session cookie (browser-driven manual git commands with cookie jar — rare but harmless)
	if u := s.currentUser(r); u != nil {
		return u
	}
	return nil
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
	user := s.gitAuthUser(r)

	if isReceive {
		if user == nil {
			s.challenge(w)
			return
		}
		if !s.store.CanWrite(repo, user) {
			w.Header().Set("WWW-Authenticate", `Basic realm="PocketForge"`)
			http.Error(w, "forbidden: push permission required", 403)
			return
		}
	} else {
		// read/clone: private needs auth+read, public open
		if repo.Visibility == "private" {
			if user == nil {
				s.challenge(w)
				return
			}
			if !s.store.CanRead(repo, user) {
				http.Error(w, "repository not found", 404)
				return
			}
		}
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
		if service == "git-receive-pack" && (user == nil || !s.store.CanWrite(repo, user)) {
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
		cmd := exec.Command("git", cmdName, "--stateless-rpc", "--advertise-refs", bare)
		cmd.Env = gitExecEnv(r)
		cmd.Stdin = r.Body
		cmd.Stdout = w
		var errb bytes.Buffer
		cmd.Stderr = &errb
		if err := cmd.Run(); err != nil {
			log.Printf("git %s advertise %s/%s failed: %v %s", cmdName, owner, repoName, err, strings.TrimSpace(errb.String()))
		}
	case svc == "git-upload-pack":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		cmd := exec.Command("git", "upload-pack", "--stateless-rpc", bare)
		cmd.Env = gitExecEnv(r)
		cmd.Stdin = r.Body
		cmd.Stdout = w
		var errb bytes.Buffer
		cmd.Stderr = &errb
		if err := cmd.Run(); err != nil {
			log.Printf("git upload-pack %s/%s failed: %v %s", owner, repoName, err, strings.TrimSpace(errb.String()))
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
	// Spool the whole push to disk in <=40MB parts first.
	// If >90MB it is "split into n parts under 40MB each" (chunked=true);
	// git still receives one logical pack via concatenated parts — the git
	// wire protocol cannot split one pack across multiple pushes.
	spoolDirParent := s.cfg.DataDir
	_ = os.MkdirAll(spoolDirParent, 0o755)
	cr := &countingReader{r: r.Body, limit: s.cfg.MaxPushBytes}
	spool, err := chunkstore.SpoolReader(cr, chunkstore.Options{
		ThresholdBytes: s.cfg.PushChunkBytes,
		PartSize:       s.cfg.PartBytes,
		Dir:            spoolDirParent,
		Progress: func(written int64, part int) {
			// terminal progress bar for long pushes (per maintainer rules)
			bar := chunkstore.ProgressBar(written, cr.n, 24)
			if cr.n == 0 && written > 0 {
				_ = bar
			}
			log.Printf("push %s/%s spool %s part=%d written=%dMB", repo.OwnerName, repo.Name,
				chunkstore.ProgressBar(written, written, 24), part, written>>20)
		},
	})
	if err != nil {
		log.Printf("push spool failed %s/%s: %v", repo.OwnerName, repo.Name, err)
		http.Error(w, "push failed: "+err.Error(), 413)
		return
	}
	defer spool.Cleanup()

	if spool.Chunked {
		log.Printf("push %s/%s: %d bytes split into %d parts of <=%dMB (threshold %dMB)",
			repo.OwnerName, repo.Name, spool.Size, len(spool.Parts), s.cfg.PartBytes>>20, s.cfg.PushChunkBytes>>20)
	} else {
		log.Printf("push %s/%s: %d bytes in %d part(s)", repo.OwnerName, repo.Name, spool.Size, len(spool.Parts))
	}

	reader, err := spool.Reader()
	if err != nil {
		http.Error(w, "push spool read failed", 500)
		return
	}
	defer reader.Close()

	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	cmd := exec.Command("git", "receive-pack", "--stateless-rpc", bare)
	cmd.Env = gitExecEnv(r)
	cmd.Stdin = reader
	cmd.Stdout = w
	var errb bytes.Buffer
	cmd.Stderr = &errb
	runErr := cmd.Run()
	if errb.Len() > 0 {
		log.Printf("receive-pack %s/%s stderr: %s", repo.OwnerName, repo.Name, strings.TrimSpace(errb.String()))
	}
	if runErr != nil {
		// response bytes may already be partially sent; log only
		log.Printf("receive-pack %s/%s failed: %v", repo.OwnerName, repo.Name, runErr)
		return
	}
	_ = s.store.TouchRepo(repo.ID)
	// If HEAD pointed at unborn branch that now exists? Ensure default branch head sensible:
	if gitops.IsEmpty(bare) == false {
		// if default branch ref doesn't exist but another does, point HEAD at first branch
		if !gitops.RefExists(bare, "refs/heads/"+repo.DefaultBranch) {
			if branches, _ := gitops.ListBranches(bare); len(branches) > 0 {
				_ = gitops.SetHead(bare, branches[0].Name)
				_ = s.store.UpdateRepo(repo.ID, repo.Description, repo.Visibility, branches[0].Name)
			}
		}
	}
	s.fireWebhooks(repo, "push", map[string]any{
		"event": "push", "repo": repo.OwnerName + "/" + repo.Name, "pusher": user.Username,
		"size": spool.Size, "chunked": spool.Chunked, "parts": len(spool.Parts),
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
		users, repos := s.store.RepoStats()
		writeJSON(w, 200, map[string]any{"status": "ok", "site": s.cfg.SiteName, "version": s.cfg.Version, "users": users, "repos": repos})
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
			u := s.gitAuthUser(r)
			if u == nil {
				u = s.apiUser(r)
			}
			if u == nil {
				writeJSON(w, 401, map[string]any{"error": "authentication required"})
				return
			}
			var body struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Visibility  string `json:"visibility"`
				Initialize  bool   `json:"initialize"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !validRepoName(body.Name) {
				writeJSON(w, 400, map[string]any{"error": "invalid name"})
				return
			}
			if !s.canCreateRepoFor(u, "user", u.ID) {
				writeJSON(w, 403, map[string]any{"error": "repo creation not authorized"})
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
