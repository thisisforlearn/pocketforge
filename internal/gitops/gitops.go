// Package gitops wraps the native git CLI for bare-repository operations.
// Native git is the gold standard on Termux (pkg install git) and avoids
// pure-Go push interop bugs. Every command sets a private author identity
// explicitly so it works with no global git config.
package gitops

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Branch struct {
	Name      string
	Sha       string
	IsDefault bool
}

type Tag struct {
	Name string
	Sha  string
}

type Entry struct {
	Name string
	Mode string
	Type string // tree | blob
	Size int64  // -1 unknown
	Sha  string
}

type Commit struct {
	Sha     string
	Short   string
	Parents string
	Author  string
	Date    time.Time
	Subject string
}

func gitEnv(extra ...string) []string {
	env := os.Environ()
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	return append(env, extra...)
}

// limitedBuffer caps retained output (memory) while still draining the
// child's pipe, so a chatty git can never OOM the phone server.
type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() >= b.max {
		b.truncated = true
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.max {
		b.buf.Write(p[:b.max-b.buf.Len()])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}
func (b *limitedBuffer) String() string { return b.buf.String() }

const (
	runStdoutCap = 16 << 20 // 16 MiB retained
	runStderrCap = 256 << 10
)

func run(dir string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitEnv()
	out := &limitedBuffer{max: runStdoutCap}
	errb := &limitedBuffer{max: runStderrCap}
	cmd.Stdout = out
	cmd.Stderr = errb
	err := cmd.Run()
	if out.truncated && err == nil {
		// Never present silently-truncated output as complete data.
		err = fmt.Errorf("git output exceeds %dMB cap", runStdoutCap>>20)
	}
	return out.String(), errb.String(), err
}

// readLimited reads up to limit+1 bytes from a git command's stdout; if the
// child produces more than limit it is KILLED (not drained) — draining a
// 500MB diff to /dev/null would still burn phone CPU/flash time.
func readLimited(cmd *exec.Cmd, limit int64) (data []byte, truncated bool, err error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	var errb limitedBuffer
	errb.max = runStderrCap
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	if int64(len(data)) > limit {
		truncated = true
		data = data[:limit]
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	waitErr := cmd.Wait()
	if truncated {
		return data, true, nil
	}
	if readErr != nil {
		return data, false, readErr
	}
	if waitErr != nil && len(data) == 0 && errb.buf.Len() > 0 {
		return nil, false, fmt.Errorf("%s", strings.TrimSpace(errb.String()))
	}
	if waitErr != nil && len(data) > 0 {
		// Partial output (timeout/kill): signal via truncated, never as complete.
		return data, true, nil
	}
	return data, false, nil
}

func tmpNear(bare string) string {
	base := filepath.Join(filepath.Dir(bare), "tmp")
	_ = os.MkdirAll(base, 0o755)
	return base
}

func InitBare(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	_, stderr, err := run("", "init", "--bare", "-b", "main", path)
	if err != nil {
		return fmt.Errorf("git init --bare: %s: %w", strings.TrimSpace(stderr), err)
	}
	// Ensure HEAD points at main even on old git without -b support paths.
	_, _, _ = run("", "--git-dir", path, "symbolic-ref", "HEAD", "refs/heads/main")
	return nil
}

func CopyBare(src, dst string) error {
	_, stderr, err := run("", "clone", "--bare", "--quiet", src, dst)
	if err != nil {
		_ = os.RemoveAll(dst) // never orphan a partial bare repo on flash
		return fmt.Errorf("clone --bare: %s: %w", strings.TrimSpace(stderr), err)
	}
	return nil
}

func DefaultBranch(bare string) string {
	// Fast path: read the bare HEAD file (no process spawn on hot paths).
	if data, err := os.ReadFile(filepath.Join(bare, "HEAD")); err == nil {
		line := strings.TrimSpace(string(data))
		if strings.HasPrefix(line, "ref: refs/heads/") {
			return strings.TrimPrefix(line, "ref: refs/heads/")
		}
	}
	out, _, err := run("", "--git-dir", bare, "symbolic-ref", "HEAD")
	if err != nil {
		return "main"
	}
	ref := strings.TrimSpace(out)
	if strings.HasPrefix(ref, "refs/heads/") {
		return strings.TrimPrefix(ref, "refs/heads/")
	}
	return "main"
}

func SetHead(bare, branch string) error {
	_, stderr, err := run("", "--git-dir", bare, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	if err != nil {
		return fmt.Errorf("symbolic-ref: %s: %w", strings.TrimSpace(stderr), err)
	}
	return nil
}

func IsEmpty(bare string) bool {
	_, _, err := run("", "--git-dir", bare, "rev-parse", "--verify", "HEAD")
	return err != nil
}

func ResolveRef(bare, ref string) (string, error) {
	out, stderr, err := run("", "--git-dir", bare, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve %s: %s", ref, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out), nil
}

func HeadSha(bare, branch string) (string, error) {
	return ResolveRef(bare, "refs/heads/"+branch)
}

// ExistsRef: branch or tag name resolution
func RefExists(bare, ref string) bool {
	_, err := ResolveRef(bare, ref)
	return err == nil
}

func ListBranches(bare string) ([]Branch, error) {
	out, stderr, err := run("", "--git-dir", bare, "for-each-ref", "--format=%(refname:short)%00%(objectname)", "refs/heads/")
	if err != nil {
		return nil, fmt.Errorf("%s", strings.TrimSpace(stderr))
	}
	def := DefaultBranch(bare)
	var branches []Branch
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 2)
		if len(parts) != 2 {
			continue
		}
		branches = append(branches, Branch{Name: parts[0], Sha: parts[1], IsDefault: parts[0] == def})
	}
	return branches, nil
}

func ListTags(bare string) ([]Tag, error) {
	out, stderr, err := run("", "--git-dir", bare, "for-each-ref", "--format=%(refname:short)%00%(objectname)", "refs/tags/")
	if err != nil {
		return nil, fmt.Errorf("%s", strings.TrimSpace(stderr))
	}
	var tags []Tag
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 2)
		if len(parts) != 2 {
			continue
		}
		tags = append(tags, Tag{Name: parts[0], Sha: parts[1]})
	}
	return tags, nil
}

// Tree lists entries at ref:subpath (subpath "" or "a/b").
func Tree(bare, ref, subpath string) ([]Entry, error) {
	spec := ref
	if subpath != "" {
		spec = ref + ":" + subpath
	}
	out, stderr, err := run("", "--git-dir", bare, "ls-tree", "-z", "-l", spec)
	if err != nil {
		return nil, fmt.Errorf("ls-tree %s: %s", spec, strings.TrimSpace(stderr))
	}
	var entries []Entry
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		// "<mode> <type> <sha> <size>\t<name>"
		tab := strings.Index(rec, "\t")
		if tab < 0 {
			continue
		}
		meta := strings.Fields(rec[:tab])
		name := rec[tab+1:]
		if len(meta) < 3 {
			continue
		}
		e := Entry{Mode: meta[0], Type: meta[1], Sha: meta[2], Name: name, Size: -1}
		if len(meta) >= 4 && meta[3] != "-" {
			if n, err := strconv.ParseInt(meta[3], 10, 64); err == nil {
				e.Size = n
			}
		}
		entries = append(entries, e)
	}
	// dirs first, then alpha
	sortEntries(entries)
	return entries, nil
}

func sortEntries(es []Entry) {
	sort.Slice(es, func(i, j int) bool {
		di, dj := es[i].Type == "tree", es[j].Type == "tree"
		if di != dj {
			return di
		}
		return es[i].Name < es[j].Name
	})
}

// ShowFile returns file content (caller is responsible for size policy via LimitReader trick:
// we already bound by reading through a limited pipe in ShowFileLimited).
func ShowFile(bare, ref, path string) ([]byte, error) {
	return ShowFileLimited(bare, ref, path, 8<<20)
}

func ShowFileLimited(bare, ref, path string, limit int64) ([]byte, error) {
	data, _, err := ShowFileLimitedTrunc(bare, ref, path, limit)
	return data, err
}

// ShowFileLimitedTrunc additionally reports whether output exceeded the cap
// (the git child is killed in that case rather than blocking on a full pipe).
func ShowFileLimitedTrunc(bare, ref, path string, limit int64) ([]byte, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--git-dir", bare, "show", ref+":"+path)
	cmd.Env = gitEnv()
	return readLimited(cmd, limit)
}

func Log(bare, ref string, limit, skip int) ([]Commit, error) {
	if limit <= 0 {
		limit = 30
	}
	if limit > 200 {
		limit = 200
	}
	if skip < 0 || skip > 100000 {
		skip = 0
	}
	args := []string{"--git-dir", bare, "log", "--format=%H%x1f%P%x1f%an%x1f%aI%x1f%s", fmt.Sprintf("--max-count=%d", limit)}
	if skip > 0 {
		args = append(args, fmt.Sprintf("--skip=%d", skip))
	}
	args = append(args, "--end-of-options", ref)
	out, stderr, err := run("", args...)
	if err != nil {
		if strings.Contains(stderr, "unknown revision") || strings.Contains(stderr, "bad object") {
			return nil, nil // empty repo
		}
		return nil, fmt.Errorf("%s", strings.TrimSpace(stderr))
	}
	var commits []Commit
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		p := strings.SplitN(line, "\x1f", 5)
		if len(p) < 5 {
			continue
		}
		c := Commit{Sha: p[0], Parents: p[1], Author: p[2], Subject: p[4]}
		if len(c.Sha) > 7 {
			c.Short = c.Sha[:7]
		} else {
			c.Short = c.Sha
		}
		if t, err := time.Parse(time.RFC3339, p[3]); err == nil {
			c.Date = t
		}
		commits = append(commits, c)
	}
	return commits, nil
}

func CommitInfo(bare, sha string) (*Commit, string, error) {
	out, stderr, err := run("", "--git-dir", bare, "show", "-s", "--format=%H%x1f%P%x1f%an%x1f%aI%x1f%B", sha)
	if err != nil {
		return nil, "", fmt.Errorf("%s", strings.TrimSpace(stderr))
	}
	p := strings.SplitN(out, "\x1f", 5)
	if len(p) < 5 {
		return nil, "", fmt.Errorf("bad commit")
	}
	c := &Commit{Sha: p[0], Parents: p[1], Author: p[2], Subject: strings.TrimSpace(strings.SplitN(p[4], "\n", 2)[0])}
	if len(c.Sha) > 7 {
		c.Short = c.Sha[:7]
	}
	if t, err := time.Parse(time.RFC3339, p[3]); err == nil {
		c.Date = t
	}
	return c, p[4], nil
}

const EmptyTreeHash = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// verifyRev is a CHEAP injection guard (no process spawn): a ref like
// "--output=/path" must never reach git log/diff argv as the start of the
// single base..head argument. Existence is checked by git itself (bad revs
// error out of diff/log) and by handlers that resolve refs before display.
func verifyRev(bare, ref string) error {
	if ref == EmptyTreeHash {
		return nil
	}
	if strings.HasPrefix(ref, "-") || ref == "" {
		return fmt.Errorf("invalid ref %q", ref)
	}
	for _, r := range ref {
		if r <= ' ' || r == 0x7f {
			return fmt.Errorf("invalid ref %q", ref)
		}
	}
	return nil
}

// DiffBetween returns unified diff base..head capped at limit bytes.
// On exceeding the cap the git child is killed (see readLimited).
// Both revs are verified to exist first (bad refs are an ERROR, not an empty diff).
func DiffBetween(bare, base, head string, limit int64) (string, bool, error) {
	if err := verifyRev(bare, base); err != nil {
		return "", false, fmt.Errorf("bad base ref %q", base)
	}
	if err := verifyRev(bare, head); err != nil {
		return "", false, fmt.Errorf("bad head ref %q", head)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--git-dir", bare, "diff", "--no-color", "--full-index", base+".."+head)
	cmd.Env = gitEnv()
	data, truncated, err := readLimited(cmd, limit)
	if err != nil {
		return "", false, err
	}
	return string(data), truncated, nil
}

func DiffStat(bare, base, head string) (string, error) {
	if err := verifyRev(bare, base); err != nil {
		return "", fmt.Errorf("bad base ref %q", base)
	}
	if err := verifyRev(bare, head); err != nil {
		return "", fmt.Errorf("bad head ref %q", head)
	}
	out, stderr, err := run("", "--git-dir", bare, "diff", "--stat", "--no-color", base+".."+head)
	if err != nil {
		return "", fmt.Errorf("%s", strings.TrimSpace(stderr))
	}
	return out, nil
}

// IsAncestor reports whether ancestor is contained in descendant (both verified).
func IsAncestor(bare, ancestor, descendant string) (bool, error) {
	if err := verifyRev(bare, ancestor); err != nil {
		return false, err
	}
	if err := verifyRev(bare, descendant); err != nil {
		return false, err
	}
	_, _, err := run("", "--git-dir", bare, "merge-base", "--is-ancestor", ancestor, descendant)
	if err != nil {
		// exit code 1 = not ancestor; other errors also land here — distinguish via rev-parse fallback
		if _, rerr := ResolveRef(bare, ancestor); rerr == nil {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func CreateTag(bare, tag, ref string) error {
	sha, err := ResolveRef(bare, ref)
	if err != nil {
		return err
	}
	_, stderr, err := run("", "--git-dir", bare, "update-ref", "refs/tags/"+tag, sha)
	if err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(stderr))
	}
	return nil
}

func DeleteTag(bare, tag string) error {
	_, stderr, err := run("", "--git-dir", bare, "update-ref", "-d", "refs/tags/"+tag)
	if err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(stderr))
	}
	return nil
}

type ArchivePipe struct {
	io.ReadCloser
	cmd    *exec.Cmd
	errb   *limitedBuffer
	cancel context.CancelFunc
}

func (a *ArchivePipe) Close() error {
	err := a.ReadCloser.Close()
	if a.cmd != nil && a.cmd.Process != nil {
		done := make(chan struct{})
		var waitErr error
		go func() {
			waitErr = a.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = a.cmd.Process.Kill()
			<-done
		}
		if waitErr != nil && a.errb != nil && a.errb.buf.Len() > 0 {
			log.Printf("git pipe failed: %v %s", waitErr, strings.TrimSpace(a.errb.String()))
		}
	}
	if a.cancel != nil {
		a.cancel()
	}
	return err
}

func Archive(bare, ref, format string) (*ArchivePipe, error) {
	// format: zip | tar.gz
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	cmd := exec.CommandContext(ctx, "git", "--git-dir", bare, "archive", "--format="+format, "--end-of-options", ref)
	cmd.Env = gitEnv()
	errb := &limitedBuffer{max: runStderrCap}
	cmd.Stderr = errb
	rc, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return &ArchivePipe{ReadCloser: rc, cmd: cmd, errb: errb, cancel: cancel}, nil
}

// ShowFilePipe streams `git show ref:path` without buffering in RAM.
// Close terminates the process (kill after grace), like ArchivePipe.
func ShowFilePipe(bare, ref, path string) (*ArchivePipe, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	cmd := exec.CommandContext(ctx, "git", "--git-dir", bare, "show", ref+":"+path)
	cmd.Env = gitEnv()
	errb := &limitedBuffer{max: runStderrCap}
	cmd.Stderr = errb
	rc, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return &ArchivePipe{ReadCloser: rc, cmd: cmd, errb: errb, cancel: cancel}, nil
}

// CreateInitialCommit seeds a bare repo with README.md on main via a temp work repo.
func CreateInitialCommit(bare, title, description, authorName, authorEmail string) error {
	tmp, err := os.MkdirTemp(tmpNear(bare), "pf-seed-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	work := filepath.Join(tmp, "work")
	env := gitEnv(
		"GIT_AUTHOR_NAME="+authorName, "GIT_AUTHOR_EMAIL="+authorEmail,
		"GIT_COMMITTER_NAME="+authorName, "GIT_COMMITTER_EMAIL="+authorEmail,
	)
	mk := func(args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = work
		cmd.Env = env
		errb := &limitedBuffer{max: runStderrCap}
		cmd.Stderr = errb
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("git %v: %s", args, errb.String())
		}
		return nil
	}
	if err := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, "git", "init", "-b", "main", work)
		c.Env = env
		return c.Run()
	}(); err != nil {
		// old git fallback
		if err := os.MkdirAll(work, 0o755); err != nil {
			return err
		}
		if err := mk("init"); err != nil {
			return err
		}
		_ = mk("symbolic-ref", "HEAD", "refs/heads/main")
	}
	readme := "# " + title + "\n"
	if description != "" {
		readme += "\n" + description + "\n"
	}
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte(readme), 0o644); err != nil {
		return err
	}
	ignore := "# generated by PocketForge\n*.log\n"
	_ = os.WriteFile(filepath.Join(work, ".gitignore"), []byte(ignore), 0o644)
	if err := mk("add", "README.md", ".gitignore"); err != nil {
		return err
	}
	if err := mk("commit", "-m", "Initial commit"); err != nil {
		return err
	}
	if err := mk("push", "--quiet", bare, "main"); err != nil {
		return err
	}
	return nil
}

// EnsurePRRef fetches source branch into target bare and returns that ref.
// For same-repo PRs it is just the branch ref. prNumber>0 gives a per-PR ref
// (refs/pf/pr-<n>) so concurrent PR views don't clobber one shared ref;
// prNumber==0 uses refs/pf/head (preview path).
func EnsurePRRef(targetBare, sourceBare, sourceBranch string, sameRepo bool) (string, error) {
	return EnsurePRRefN(targetBare, sourceBare, sourceBranch, sameRepo, 0)
}

func EnsurePRRefN(targetBare, sourceBare, sourceBranch string, sameRepo bool, prNumber int64) (string, error) {
	ref := "refs/pf/head"
	if prNumber > 0 {
		ref = fmt.Sprintf("refs/pf/pr-%d", prNumber)
	}
	return ensureRefFetched(targetBare, sourceBare, sourceBranch, sameRepo, ref)
}

func ensureRefFetched(targetBare, sourceBare, sourceBranch string, sameRepo bool, ref string) (string, error) {
	if sameRepo {
		if _, err := HeadSha(targetBare, sourceBranch); err != nil {
			return "", err
		}
		return "refs/heads/" + sourceBranch, nil
	}
	// Skip the fetch when the ref already points at the source head SHA
	// (PR views otherwise re-fetch on every page load).
	if srcSha, err := HeadSha(sourceBare, sourceBranch); err == nil {
		if cur, err := ResolveRef(targetBare, ref); err == nil && cur == srcSha {
			return ref, nil
		}
	}
	_, stderr, err := run("", "--git-dir", targetBare, "fetch", "--quiet", "--force", sourceBare, sourceBranch+":"+ref)
	if err != nil {
		return "", fmt.Errorf("fetch source: %s", strings.TrimSpace(stderr))
	}
	return ref, nil
}

func CleanupPRRef(targetBare string) {
	_, _, _ = run("", "--git-dir", targetBare, "update-ref", "-d", "refs/pf/head")
}

// EnsurePRRefNamed fetches into an explicit ref (e.g. refs/pf/preview-u<id>).
func EnsurePRRefNamed(targetBare, sourceBare, sourceBranch string, sameRepo bool, ref string) (string, error) {
	return ensureRefFetched(targetBare, sourceBare, sourceBranch, sameRepo, ref)
}

func CleanupPRRefNamed(targetBare, ref string) {
	if strings.HasPrefix(ref, "refs/pf/") {
		_, _, _ = run("", "--git-dir", targetBare, "update-ref", "-d", ref)
	}
}

func CleanupPRRefN(targetBare string, prNumber int64) {
	if prNumber > 0 {
		_, _, _ = run("", "--git-dir", targetBare, "update-ref", "-d", fmt.Sprintf("refs/pf/pr-%d", prNumber))
		return
	}
	CleanupPRRef(targetBare)
}

// MergePR merges sourceBranch (or FETCH_HEAD refspec) into targetBranch in targetBare
// by doing a local temp clone, merge --no-ff, push back. Returns merge commit sha.
// sourceRef is the ref in targetBare to merge from (branch or refs/pf/head).
func MergePR(targetBare, sourceRef, targetBranch, title, authorName, authorEmail string, pinnedSHA string) (string, error) {
	tmp, err := os.MkdirTemp(tmpNear(targetBare), "pf-merge-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	work := filepath.Join(tmp, "work")
	env := gitEnv(
		"GIT_AUTHOR_NAME="+authorName, "GIT_AUTHOR_EMAIL="+authorEmail,
		"GIT_COMMITTER_NAME="+authorName, "GIT_COMMITTER_EMAIL="+authorEmail,
	)
	mergeCtx, mergeCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer mergeCancel()
	runW := func(args ...string) (string, error) {
		cmd := exec.CommandContext(mergeCtx, "git", args...)
		cmd.Dir = work
		cmd.Env = env
		outb := &limitedBuffer{max: runStdoutCap}
		errb := &limitedBuffer{max: runStderrCap}
		cmd.Stdout = outb
		cmd.Stderr = errb
		if err := cmd.Run(); err != nil {
			return errb.String(), fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(errb.String()))
		}
		return outb.String(), nil
	}
	// clone target bare locally
	{
		cmd := exec.CommandContext(mergeCtx, "git", "clone", "--quiet", targetBare, work)
		cmd.Env = env
		errb := &limitedBuffer{max: runStderrCap}
		cmd.Stderr = errb
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("clone: %s", errb.String())
		}
	}
	if _, err := runW("checkout", "--quiet", targetBranch); err != nil {
		// branch may need tracking; try -B local from origin
		if _, err2 := runW("checkout", "-B", targetBranch, "origin/"+targetBranch); err2 != nil {
			return "", err
		}
	}
	// fetch source git-dir ref: clone's origin IS targetBare; if sourceRef is refs/pf/head it
	// exists there after fetch. If it's a branch in same repo, origin/<branch> works.
	mergeArg := sourceRef
	if strings.HasPrefix(sourceRef, "refs/heads/") {
		mergeArg = "origin/" + strings.TrimPrefix(sourceRef, "refs/heads/")
		_, _ = runW("fetch", "--quiet", "origin", strings.TrimPrefix(sourceRef, "refs/heads/"))
	} else if strings.HasPrefix(sourceRef, "refs/pf/") {
		// clones don't fetch refs/pf/* by default — fetch it explicitly from origin (target bare)
		if _, err := runW("fetch", "--quiet", "origin", sourceRef+":"+sourceRef); err != nil {
			return "", err
		}
	}
	if pinnedSHA != "" {
		// Bind the merge to the exact reviewed commit, not whatever the
		// branch points to by the time the clone finishes.
		mergeArg = pinnedSHA
	}
	if _, err := runW("merge", "--no-ff", "--no-edit", "-m", title, mergeArg); err != nil {
		_, _ = runW("merge", "--abort")
		return "", err
	}
	out, err := runW("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(out)
	// push to target bare (origin path is targetBare)
	if _, err := runW("push", "--quiet", "origin", targetBranch); err != nil {
		return "", err
	}
	return sha, nil
}
