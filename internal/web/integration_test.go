package web

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"pocketforge/internal/gitops"
	"pocketforge/internal/store"
)

func mustGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
}

func newTestServer(t *testing.T) (*httptest.Server, *Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	repos := filepath.Join(dir, "repos")
	if err := os.MkdirAll(repos, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	srv, err := New(Config{
		SiteName: "PocketForgeTest", DataDir: dir, ReposDir: repos, Version: "test",
		MaxPushBytes: 1024 << 20, PushChunkBytes: 90 << 20, PartBytes: 40 << 20,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, srv, st
}

func newClient(t *testing.T) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func getCSRF(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	m := csrfRe.FindSubmatch(body)
	if m == nil {
		t.Fatalf("no csrf at %s status=%d body=%.500s", url, resp.StatusCode, body)
	}
	return string(m[1])
}

func postForm(t *testing.T, c *http.Client, url string, vals url.Values) (*http.Response, string) {
	t.Helper()
	resp, err := c.PostForm(url, vals)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func registerUser(t *testing.T, c *http.Client, base, username, password string) {
	t.Helper()
	csrf := getCSRF(t, c, base+"/register")
	resp, body := postForm(t, c, base+"/register", url.Values{
		"csrf": {csrf}, "username": {username}, "email": {username + "@example.test"}, "password": {password},
	})
	if resp.StatusCode != 303 {
		t.Fatalf("register %s status=%d body=%.900s", username, resp.StatusCode, body)
	}
}

func makeToken(t *testing.T, c *http.Client, base string, password string) string {
	t.Helper()
	csrf := getCSRF(t, c, base+"/settings")
	_, body := postForm(t, c, base+"/settings", url.Values{
		"csrf": {csrf}, "action": {"token"}, "name": {"test-token"}, "current_password": {password}, "scope": {"write"},
	})
	m := regexp.MustCompile(`pf_[a-f0-9]{48}`).FindString(body)
	if m == "" {
		t.Fatalf("token not found in settings body=%.800s", body)
	}
	return m
}

func runGitCmd(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func authedURL(base, user, token, owner, repo string) string {
	u, _ := url.Parse(base)
	return "http://" + user + ":" + token + "@" + u.Host + "/" + owner + "/" + repo + ".git"
}
func plainURL(base, owner, repo string) string { return base + "/" + owner + "/" + repo + ".git" }

func setupWorkRepo(t *testing.T, urlStr, user string) string {
	t.Helper()
	dir := t.TempDir()
	runGitCmd(t, dir, nil, "init", "-b", "main")
	runGitCmd(t, dir, nil, "config", "user.email", user+"@example.test")
	runGitCmd(t, dir, nil, "config", "user.name", user)
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello pocketforge\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n\nFirst repo.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, dir, nil, "add", ".")
	runGitCmd(t, dir, nil, "commit", "-m", "initial")
	runGitCmd(t, dir, []string{"GIT_TERMINAL_PROMPT=0"}, "push", urlStr, "main")
	return dir
}

func TestEndToEndGitFlow(t *testing.T) {
	mustGit(t)
	ts, srv, st := newTestServer(t)
	base := ts.URL

	// admin registers (first user)
	admin := newClient(t)
	registerUser(t, admin, base, "vaibhav", "correct-horse-1")
	adminUser, err := st.UserByUsername("vaibhav")
	if err != nil || !adminUser.IsAdmin {
		t.Fatalf("first user should be admin: %+v err=%v", adminUser, err)
	}
	token := makeToken(t, admin, base, "correct-horse-1")

	// create public repo demo (no init, we push real content)
	csrf := getCSRF(t, admin, base+"/new")
	resp, _ := postForm(t, admin, base+"/new", url.Values{
		"csrf": {csrf}, "name": {"demo"}, "description": {"demo repo"}, "visibility": {"public"},
	})
	if resp.StatusCode != 303 {
		t.Fatalf("create repo status=%d loc=%s", resp.StatusCode, resp.Header.Get("Location"))
	}
	repo, err := st.RepoByOwnerName("vaibhav", "demo")
	if err != nil {
		t.Fatal(err)
	}

	// real git push with token
	setupWorkRepo(t, authedURL(base, "vaibhav", token, "vaibhav", "demo"), "vaibhav")

	// anon clone (public)
	cloneDir := filepath.Join(t.TempDir(), "clone1")
	runGitCmd(t, "", []string{"GIT_TERMINAL_PROMPT=0"}, "clone", "--quiet", plainURL(base, "vaibhav", "demo"), cloneDir)
	content, err := os.ReadFile(filepath.Join(cloneDir, "hello.txt"))
	if err != nil || !strings.Contains(string(content), "hello pocketforge") {
		t.Fatalf("clone content wrong: %q err=%v", content, err)
	}

	// unauthenticated push must fail
	badDir := t.TempDir()
	runGitCmd(t, badDir, nil, "init", "-b", "main")
	runGitCmd(t, badDir, nil, "config", "user.email", "x@example.test")
	runGitCmd(t, badDir, nil, "config", "user.name", "x")
	_ = os.WriteFile(filepath.Join(badDir, "x.txt"), []byte("x\n"), 0o644)
	runGitCmd(t, badDir, nil, "add", ".")
	runGitCmd(t, badDir, nil, "commit", "-m", "x")
	cmd := exec.Command("git", "-c", "credential.helper=", "push", plainURL(base, "vaibhav", "demo"), "main")
	cmd.Dir = badDir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("unauthenticated push unexpectedly succeeded:\n%s", out)
	}

	// second user bob: fork (allowed without canCreate), push feature, open PR, admin merges
	bob := newClient(t)
	registerUser(t, bob, base, "bob", "bob-password-9")
	bobUser, _ := st.UserByUsername("bob")
	if bobUser.CanCreateRepo {
		t.Fatalf("bob should NOT have can_create by default")
	}
	bobToken := makeToken(t, bob, base, "bob-password-9")

	csrf = getCSRF(t, bob, base+"/vaibhav/demo/fork")
	resp, body := postForm(t, bob, base+"/vaibhav/demo/fork", url.Values{
		"csrf": {csrf}, "name": {"demo"}, "visibility": {"public"},
	})
	if resp.StatusCode != 303 {
		t.Fatalf("fork status=%d body=%.400s", resp.StatusCode, body)
	}
	bobRepo, err := st.RepoByOwnerName("bob", "demo")
	if err != nil {
		t.Fatalf("bob fork missing: %v", err)
	}

	// bob clones his fork, adds feature branch
	bobClone := filepath.Join(t.TempDir(), "bobclone")
	runGitCmd(t, "", []string{"GIT_TERMINAL_PROMPT=0"}, "clone", "--quiet", authedURL(base, "bob", bobToken, "bob", "demo"), bobClone)
	runGitCmd(t, bobClone, nil, "config", "user.email", "bob@example.test")
	runGitCmd(t, bobClone, nil, "config", "user.name", "bob")
	runGitCmd(t, bobClone, nil, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(bobClone, "feature.txt"), []byte("feature work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, bobClone, nil, "add", ".")
	runGitCmd(t, bobClone, nil, "commit", "-m", "add feature")
	runGitCmd(t, bobClone, []string{"GIT_TERMINAL_PROMPT=0"}, "push", "origin", "feature")

	// bob opens PR against vaibhav/demo
	csrf = getCSRF(t, bob, base+"/vaibhav/demo/pulls/new")
	resp, body = postForm(t, bob, base+"/vaibhav/demo/pulls/new", url.Values{
		"csrf": {csrf}, "action": {"create"}, "title": {"Add feature"}, "body": {"pls"},
		"base_branch": {"main"}, "head_branch": {"feature"}, "head_repo_id": {intStr(bobRepo.ID)},
	})
	if resp.StatusCode != 303 {
		t.Fatalf("create PR status=%d body=%.600s", resp.StatusCode, body)
	}
	pull, err := st.PullByNumber(repo.ID, 1)
	if err != nil {
		t.Fatalf("PR not stored: %v", err)
	}

	// admin merges PR (must submit the reviewed head_sha pin, like the real form)
	csrf = getCSRF(t, admin, base+"/vaibhav/demo/pulls/1")
	{
		pullPageResp, err := admin.Get(base + "/vaibhav/demo/pulls/1")
		if err != nil {
			t.Fatal(err)
		}
		pageBody, _ := io.ReadAll(pullPageResp.Body)
		pullPageResp.Body.Close()
		m := regexp.MustCompile(`name="head_sha" value="([a-f0-9]{40})"`).FindSubmatch(pageBody)
		if m == nil {
			t.Fatalf("head_sha pin not found on PR page: %.600s", pageBody)
		}
		resp, body = postForm(t, admin, base+"/vaibhav/demo/pulls/1", url.Values{
			"csrf": {csrf}, "action": {"merge"}, "head_sha": {string(m[1])},
		})
	}
	if resp.StatusCode != 303 {
		t.Fatalf("merge status=%d body=%.600s", resp.StatusCode, body)
	}
	pull, _ = st.PullByNumber(repo.ID, 1)
	if pull.State != "merged" {
		t.Fatalf("PR state=%s want merged (merge_commit=%s)", pull.State, pull.MergeCommit)
	}
	// verify merged content in fresh clone of vaibhav/demo main
	clone2 := filepath.Join(t.TempDir(), "clone2")
	runGitCmd(t, "", []string{"GIT_TERMINAL_PROMPT=0"}, "clone", "--quiet", plainURL(base, "vaibhav", "demo"), clone2)
	if _, err := os.Stat(filepath.Join(clone2, "feature.txt")); err != nil {
		t.Fatalf("feature.txt missing after merge: %v", err)
	}

	// issues: bob opens + comments
	csrf = getCSRF(t, bob, base+"/vaibhav/demo/issues")
	resp, _ = postForm(t, bob, base+"/vaibhav/demo/issues", url.Values{
		"csrf": {csrf}, "title": {"Bug report"}, "body": {"it broke"},
	})
	if resp.StatusCode != 303 {
		t.Fatalf("issue create status=%d", resp.StatusCode)
	}
	issue, err := st.IssueByNumber(repo.ID, 1)
	if err != nil || issue.Title != "Bug report" {
		t.Fatalf("issue stored wrong: %+v err=%v", issue, err)
	}

	// release by admin
	bare := srv.BarePath(repo)
	csrf = getCSRF(t, admin, base+"/vaibhav/demo/releases")
	resp, _ = postForm(t, admin, base+"/vaibhav/demo/releases", url.Values{
		"csrf": {csrf}, "action": {"create"}, "tag": {"v0.1.0"}, "name": {"First"}, "target": {"main"}, "notes": {"hello"},
	})
	if resp.StatusCode != 303 {
		t.Fatalf("release status=%d", resp.StatusCode)
	}
	if !gitops.RefExists(bare, "refs/tags/v0.1.0") {
		t.Fatalf("git tag v0.1.0 missing")
	}

	// private repo invisible to anon
	csrf = getCSRF(t, admin, base+"/new")
	_, _ = postForm(t, admin, base+"/new", url.Values{
		"csrf": {csrf}, "name": {"secret"}, "visibility": {"private"},
	})
	anon := newClient(t)
	resp2, err := anon.Get(base + "/vaibhav/secret")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 404 {
		t.Fatalf("anon private repo page status=%d want 404", resp2.StatusCode)
	}
	if sr, err := st.RepoByOwnerName("vaibhav", "secret"); err != nil || sr.Visibility != "private" {
		t.Fatalf("secret repo not created private: %+v err=%v", sr, err)
	}
	secretClone := filepath.Join(t.TempDir(), "secretclone")
	// credential.helper= : never let a local credential manager supply the
	// token saved from earlier pushes in this same test (non-deterministic).
	cmd = exec.Command("git", "-c", "credential.helper=", "clone", "--quiet", plainURL(base, "vaibhav", "secret"), secretClone)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("anon clone of private repo unexpectedly succeeded:\n%s", out)
	}

	// web UI smoke: repo page contains feature.txt
	resp3, err := anon.Get(base + "/vaibhav/demo")
	if err != nil {
		t.Fatal(err)
	}
	b3, _ := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if resp3.StatusCode != 200 || !strings.Contains(string(b3), "feature.txt") {
		t.Fatalf("repo page status=%d contains feature=%v", resp3.StatusCode, strings.Contains(string(b3), "feature.txt"))
	}
}

// TestChunkedPushWiring proves the >threshold spool path works through
// receive-pack: with tiny injected thresholds (1KB / 256B parts) a ~5KB push
// MUST go through the multi-part spool and still clone back byte-identical.
// Production thresholds are 90MB / 40MB (internal/chunkstore unit tests assert
// part sizes there).
func TestChunkedPushWiring(t *testing.T) {
	mustGit(t)
	dir := t.TempDir()
	repos := filepath.Join(dir, "repos")
	_ = os.MkdirAll(repos, 0o755)
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	srv, err := New(Config{
		SiteName: "PocketForgeTest", DataDir: dir, ReposDir: repos, Version: "test",
		MaxPushBytes: 1024 << 20, PushChunkBytes: 1024, PartBytes: 256, DirectPushMaxBytes: 256,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	base := ts.URL

	admin := newClient(t)
	registerUser(t, admin, base, "vaibhav", "correct-horse-1")
	token := makeToken(t, admin, base, "correct-horse-1")
	csrf := getCSRF(t, admin, base+"/new")
	resp, _ := postForm(t, admin, base+"/new", url.Values{
		"csrf": {csrf}, "name": {"big"}, "visibility": {"public"},
	})
	if resp.StatusCode != 303 {
		t.Fatalf("create repo status=%d", resp.StatusCode)
	}
	// ~5KB of pseudo-random (low compressibility) content
	work := t.TempDir()
	runGitCmd(t, work, nil, "init", "-b", "main")
	runGitCmd(t, work, nil, "config", "user.email", "v@example.test")
	runGitCmd(t, work, nil, "config", "user.name", "vaibhav")
	data := make([]byte, 5000)
	for i := range data {
		data[i] = byte((i*2654435761 + i*i) >> 13)
	}
	if err := os.WriteFile(filepath.Join(work, "blob.bin"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, work, nil, "add", ".")
	runGitCmd(t, work, nil, "commit", "-m", "big")
	runGitCmd(t, work, []string{"GIT_TERMINAL_PROMPT=0"}, "push", authedURL(base, "vaibhav", token, "vaibhav", "big"), "main")

	cloneDir := filepath.Join(t.TempDir(), "bigclone")
	runGitCmd(t, "", []string{"GIT_TERMINAL_PROMPT=0"}, "clone", "--quiet", plainURL(base, "vaibhav", "big"), cloneDir)
	got, err := os.ReadFile(filepath.Join(cloneDir, "blob.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(data) {
		t.Fatalf("chunked push clone size %d want %d", len(got), len(data))
	}
	for i := range data {
		if got[i] != data[i] {
			t.Fatalf("chunked push corrupt at byte %d", i)
		}
	}
}

func intStr(v int64) string {
	return strings.TrimSpace(strings.Repeat("", 0) + itoa(v))
}
func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
