package web

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"pocketforge/internal/gitops"
	"pocketforge/internal/store"
)

func execGit(bare string, args ...string) (string, string, error) {
	full := append([]string{"--git-dir", bare}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", full...)
	out := &cappedBuffer{max: 1 << 20}
	errb := &cappedBuffer{max: 256 << 10}
	cmd.Stdout = out
	cmd.Stderr = errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

func copyBuffer(w io.Writer, r io.Reader) (int64, error) {
	buf := make([]byte, 256<<10)
	return io.CopyBuffer(w, r, buf)
}

// ---------- explore / search ----------

func (s *Server) handleExplore(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	data := map[string]any{"Title": "Explore", "Q": q}
	if q == "" {
		repos, err := s.store.ListPublicRepos(50)
		if err != nil {
			log.Printf("explore list failed: %v", err)
			data["Err"] = "Could not load repositories (see server log)."
		}
		data["Repos"] = repos
	} else {
		repos, err := s.store.SearchRepos(q, 50)
		if err != nil {
			log.Printf("explore search failed: %v", err)
			data["Err"] = "Search failed (see server log)."
		}
		data["Repos"] = repos
		users, _ := s.store.SearchUsers(q, 20)
		data["Users"] = users
		data["CodeResults"] = s.searchCode(r, q)
	}
	s.render(w, r, "explore.html", data)
}

type codeHit struct {
	Repo   *store.Repo
	Branch string
	Files  []string
}

func (s *Server) searchCode(r *http.Request, q string) []codeHit {
	if q == "" {
		return nil
	}
	// Browser git work shares the phone-protection semaphore.
	if !s.gitAcquire() {
		return nil
	}
	defer s.gitRelease()
	repos, _ := s.store.ListPublicRepos(10)
	var hits []codeHit
	u := s.currentUser(r)
	// One overall deadline for the whole search (phone CPU protection).
	searchCtx, searchCancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer searchCancel()
	for _, repo := range repos {
		if !s.store.CanRead(repo, u) {
			continue
		}
		if len(hits) >= 10 {
			break
		}
		bare := s.BarePath(repo)
		if gitops.IsEmpty(bare) {
			continue
		}
		branch := gitops.DefaultBranch(bare)
		cmd := exec.CommandContext(searchCtx, "git", "--git-dir", bare, "grep", "-l", "-i", "-e", q, branch, "--")
		grepOut := &cappedBuffer{max: 256 << 10}
		cmd.Stdout = grepOut
		err := cmd.Run()
		out := grepOut.String()
		if err != nil && len(out) == 0 {
			continue
		}
		files := []string{}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			// output format "branch:file" when ref given
			if idx := strings.Index(line, ":"); idx >= 0 {
				line = line[idx+1:]
			}
			files = append(files, line)
			if len(files) >= 5 {
				break
			}
		}
		if len(files) > 0 {
			hits = append(hits, codeHit{Repo: repo, Branch: branch, Files: files})
		}
	}
	return hits
}

// ---------- issues ----------

func (s *Server) handleIssues(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	u := s.currentUser(r)
	// rest[0] == "issues"
	if len(rest) == 1 {
		// list / new (POST create)
		if r.Method == http.MethodPost {
			if u == nil {
				s.requireLogin(w, r)
				return
			}
			s.form(w, r)
			if !s.checkCSRF(w, r) {
				return
			}
			title := strings.TrimSpace(r.FormValue("title"))
			if title == "" {
				issues, _ := s.store.ListIssues(repo.ID, "open")
				openCount, closedCount := s.store.IssueCounts(repo.ID)
				data := s.repoViewData(repo, u)
				data["Tab"] = "issues"
				data["Title"] = "Issues · " + repo.OwnerName + "/" + repo.Name
				data["Issues"] = issues
				data["StateFilter"] = "open"
				data["OpenCount"] = openCount
				data["ClosedCount"] = closedCount
				data["TitleInput"] = title
				data["BodyInput"] = r.FormValue("body")
				data["Err"] = "Title is required."
				s.render(w, r, "issues.html", data)
				return
			}
			issue, err := s.store.CreateIssue(repo.ID, u.ID, title, r.FormValue("body"))
			if err != nil {
				http.Error(w, "create failed", 500)
				return
			}
			s.fireWebhooks(repo, "issues", map[string]any{"event": "issues", "repo": repo.OwnerName + "/" + repo.Name, "issue": issue.Number, "title": issue.Title})
			redirect(w, r, fmt.Sprintf("/%s/%s/issues/%d", repo.OwnerName, repo.Name, issue.Number))
			return
		}
		state := r.URL.Query().Get("state")
		if state == "" {
			state = "open"
		}
		issues, ierr := s.store.ListIssues(repo.ID, state)
		if ierr != nil {
			log.Printf("list issues failed: %v", ierr)
		}
		openCount, closedCount := s.store.IssueCounts(repo.ID)
		data := s.repoViewData(repo, u)
		data["Tab"] = "issues"
		data["Title"] = "Issues · " + repo.OwnerName + "/" + repo.Name
		data["Issues"] = issues
		data["StateFilter"] = state
		data["OpenCount"] = openCount
		data["ClosedCount"] = closedCount
		data["TitleInput"] = ""
		data["BodyInput"] = ""
		if ierr != nil {
			data["Err"] = "Could not load issues (see server log)."
		}
		s.render(w, r, "issues.html", data)
		return
	}
	// /issues/{n}
	num, err := strconv.ParseInt(rest[1], 10, 64)
	if err != nil {
		http.Error(w, "bad issue number", 400)
		return
	}
	issue, err := s.store.IssueByNumber(repo.ID, num)
	if err != nil {
		http.Error(w, "issue not found", 404)
		return
	}
	if r.Method == http.MethodPost {
		if u == nil {
			s.requireLogin(w, r)
			return
		}
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		switch r.FormValue("action") {
		case "comment":
			body := strings.TrimSpace(r.FormValue("body"))
			if body != "" {
				if err := s.store.CreateComment("issue", issue.ID, u.ID, body); err != nil {
					log.Printf("issue comment failed: %v", err)
					redirect(w, r, fmt.Sprintf("/%s/%s/issues/%d?err=Could+not+post+comment", repo.OwnerName, repo.Name, issue.Number))
					return
				}
			}
			redirect(w, r, fmt.Sprintf("/%s/%s/issues/%d#comments", repo.OwnerName, repo.Name, issue.Number))
			return
		case "close":
			if u.ID == issue.AuthorID || s.store.CanWrite(repo, u) {
				if err := s.store.SetIssueState(issue.ID, "closed"); err != nil {
					log.Printf("issue close failed: %v", err)
					redirect(w, r, fmt.Sprintf("/%s/%s/issues/%d?err=Could+not+close+issue", repo.OwnerName, repo.Name, issue.Number))
					return
				}
			}
			redirect(w, r, fmt.Sprintf("/%s/%s/issues/%d", repo.OwnerName, repo.Name, issue.Number))
			return
		case "reopen":
			if u.ID == issue.AuthorID || s.store.CanWrite(repo, u) {
				if err := s.store.SetIssueState(issue.ID, "open"); err != nil {
					log.Printf("issue reopen failed: %v", err)
					redirect(w, r, fmt.Sprintf("/%s/%s/issues/%d?err=Could+not+reopen+issue", repo.OwnerName, repo.Name, issue.Number))
					return
				}
			}
			redirect(w, r, fmt.Sprintf("/%s/%s/issues/%d", repo.OwnerName, repo.Name, issue.Number))
			return
		}
	}
	comments, cerr := s.store.ListComments("issue", issue.ID)
	if cerr != nil {
		log.Printf("list issue comments failed: %v", cerr)
	}
	data := s.repoViewData(repo, u)
	data["Tab"] = "issues"
	data["Title"] = fmt.Sprintf("#%d %s · %s/%s", issue.Number, issue.Title, repo.OwnerName, repo.Name)
	data["Issue"] = issue
	data["MdBaseLink"], data["MdBaseImg"] = mdBases(repo)
	data["Comments"] = comments
	data["CanModerate"] = u != nil && (u.ID == issue.AuthorID || s.store.CanWrite(repo, u))
	s.render(w, r, "issue.html", data)
}

// ---------- pull requests ----------

func (s *Server) listForks(repo *store.Repo) []*store.Repo {
	rows, err := s.store.DB.Query(`SELECT `+`id`+` FROM repos WHERE forked_from_id=? ORDER BY id`, repo.ID)
	if err != nil {
		return nil
	}
	// Collect IDs and close rows BEFORE RepoByID: with MaxOpenConns(1) a
	// nested query on the held connection deadlocks forever.
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	var out []*store.Repo
	for _, id := range ids {
		if rp, err := s.store.RepoByID(id); err == nil {
			out = append(out, rp)
		}
	}
	return out
}

func (s *Server) handlePulls(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	u := s.currentUser(r)
	if len(rest) == 1 {
		// list
		state := r.URL.Query().Get("state")
		if state == "" {
			state = "open"
		}
		pulls, perr := s.store.ListPulls(repo.ID, state)
		if perr != nil {
			log.Printf("list pulls failed: %v", perr)
		}
		// fill SourceOwner for same-repo
		for _, p := range pulls {
			if p.SourceRepoID == repo.ID {
				p.SourceOwner = repo.OwnerName
				p.SourceName = repo.Name
			}
		}
		data := s.repoViewData(repo, u)
		data["Tab"] = "pulls"
		data["Title"] = "Pull requests · " + repo.OwnerName + "/" + repo.Name
		data["Pulls"] = pulls
		data["StateFilter"] = state
		if perr != nil {
			data["Err"] = "Could not load pull requests (see server log)."
		}
		s.render(w, r, "pulls.html", data)
		return
	}
	if len(rest) >= 2 && rest[1] == "new" {
		s.handleNewPull(w, r, repo, u)
		return
	}
	// /pulls/{n}
	num, err := strconv.ParseInt(rest[1], 10, 64)
	if err != nil {
		http.Error(w, "bad pull number", 400)
		return
	}
	pull, err := s.store.PullByNumber(repo.ID, num)
	if err != nil {
		http.Error(w, "pull request not found", 404)
		return
	}
	if pull.SourceRepoID == repo.ID {
		pull.SourceOwner = repo.OwnerName
		pull.SourceName = repo.Name
	}
	bare := s.BarePath(repo)
	sourceBare := bare
	sameRepo := pull.SourceRepoID == repo.ID
	headMissing := false
	if !sameRepo {
		if srcRepo, err := s.store.RepoByID(pull.SourceRepoID); err == nil {
			sourceBare = s.BarePath(srcRepo)
			if pull.SourceOwner == "" {
				pull.SourceOwner = srcRepo.OwnerName
			}
			if pull.SourceName == "" {
				pull.SourceName = srcRepo.Name
			}
		} else {
			headMissing = true
		}
	}
	// Per-PR head ref (refs/pf/pr-<n>) — never a single global mutable ref.
	headRef := ""
	headSha := ""
	if pull.State == "merged" && pull.MergeCommit != "" {
		// Diff (parent..merge) is computed after the data map exists,
		// never from a same-named live branch in the target repo.
		headRef = pull.MergeCommit
	} else if pull.State == "open" || pull.State == "closed" {
		if ref, err := gitops.EnsurePRRefN(bare, sourceBare, pull.SourceBranch, sameRepo, pull.Number); err == nil {
			headRef = ref
			if sha, err := gitops.ResolveRef(bare, ref); err == nil {
				headSha = sha
			}
			if pull.State == "closed" && !sameRepo {
				// Closed PRs keep no live ref after this view (diff already extracted).
				defer gitops.CleanupPRRefN(bare, pull.Number)
			}
		} else {
			headMissing = true
			log.Printf("PR #%d head ensure failed: %v", pull.Number, err)
		}
	}
	data := s.repoViewData(repo, u)
	data["Tab"] = "pulls"
	data["Title"] = fmt.Sprintf("#%d %s · %s/%s", pull.Number, pull.Title, repo.OwnerName, repo.Name)
	data["Pull"] = pull
	data["MdBaseLink"], data["MdBaseImg"] = mdBases(repo)
	data["CanWrite"] = s.store.CanWrite(repo, u)
	data["SameRepo"] = sameRepo
	data["HeadRef"] = headRef
	data["HeadSha"] = headSha
	data["HeadMissing"] = headMissing
	if pull.State == "merged" && pull.MergeCommit != "" {
		base := emptyTreeHash
		if mc, _, err := gitops.CommitInfo(bare, pull.MergeCommit); err == nil && mc.Parents != "" {
			base = strings.Fields(mc.Parents)[0]
		}
		if stat, err := gitops.DiffStat(bare, base, pull.MergeCommit); err == nil {
			data["DiffStat"] = stat
		}
		if diff, trunc, err := gitops.DiffBetween(bare, base, pull.MergeCommit, 256<<10); err == nil {
			data["Diff"] = diff
			data["DiffTruncated"] = trunc
		}
	} else if headRef != "" {
		if stat, err := gitops.DiffStat(bare, pull.TargetBranch, headRef); err == nil {
			data["DiffStat"] = stat
		} else if _, terr := gitops.ResolveRef(bare, pull.TargetBranch); terr != nil {
			data["TargetMissing"] = true
		}
		if diff, trunc, err := gitops.DiffBetween(bare, pull.TargetBranch, headRef, 256<<10); err == nil {
			data["Diff"] = diff
			data["DiffTruncated"] = trunc
		}
	}
	if r.Method == http.MethodPost {
		s.handlePullAction(w, r, repo, pull, u, headRef)
		return
	}
	comments, cerr := s.store.ListComments("pull", pull.ID)
	if cerr != nil {
		log.Printf("list PR comments failed: %v", cerr)
	}
	data["Comments"] = comments
	s.render(w, r, "pull.html", data)
}

func (s *Server) handlePullAction(w http.ResponseWriter, r *http.Request, repo *store.Repo, pull *store.Pull, u *store.User, headRef string) {
	if u == nil {
		s.requireLogin(w, r)
		return
	}
	s.form(w, r)
	if !s.checkCSRF(w, r) {
		return
	}
	back := fmt.Sprintf("/%s/%s/pulls/%d", repo.OwnerName, repo.Name, pull.Number)
	switch r.FormValue("action") {
	case "comment":
		body := strings.TrimSpace(r.FormValue("body"))
		if body != "" {
			if err := s.store.CreateComment("pull", pull.ID, u.ID, body); err != nil {
				log.Printf("PR comment failed: %v", err)
				redirect(w, r, back+"?err=Could+not+post+comment")
				return
			}
		}
		redirect(w, r, back+"#comments")
	case "close":
		if u.ID == pull.AuthorID || s.store.CanWrite(repo, u) {
			if err := s.store.SetPullState(pull.ID, "closed"); err != nil {
				log.Printf("PR close failed: %v", err)
				redirect(w, r, back+"?err=Could+not+close+pull+request")
				return
			}
			gitops.CleanupPRRefN(s.BarePath(repo), pull.Number)
		}
		redirect(w, r, back)
	case "merge":
		if !s.store.CanWrite(repo, u) {
			http.Error(w, "forbidden", 403)
			return
		}
		if pull.State != "open" {
			redirect(w, r, back+"?err=Pull+is+not+open")
			return
		}
		bare := s.BarePath(repo)
		// Per-repo merge lock (non-blocking): no two merges race the same
		// target branch, and waiters fail fast instead of stacking up.
		lock := s.repoMergeLock(repo.ID)
		if !lock.TryLock() {
			w.Header().Set("Retry-After", "10")
			redirect(w, r, back+"?err=A+merge+is+already+in+progress+for+this+repository.+Try+again+shortly.")
			return
		}
		defer lock.Unlock()
		// Pin check: the head you reviewed must still be the head you merge.
		// Fail closed: no pin, or an unresolvable head, means no merge.
		pinned := strings.TrimSpace(r.FormValue("head_sha"))
		if pinned == "" {
			redirect(w, r, back+"?err=No+reviewed+head+recorded.+Reload+and+review+the+diff+before+merging.")
			return
		}
		cur, rerr := gitops.ResolveRef(bare, headRef)
		if rerr != nil {
			redirect(w, r, back+"?err=Head+could+not+be+verified.+Reload+before+merging.")
			return
		}
		if cur != pinned {
			redirect(w, r, back+"?err=Head+moved+since+you+reviewed+it.+Review+the+new+diff+before+merging.")
			return
		}
		// Already-contained heads must not fake a merge commit.
		if contained, err := gitops.IsAncestor(bare, headRef, pull.TargetBranch); err == nil && contained {
			redirect(w, r, back+"?err=Head+is+already+contained+in+target+branch+(nothing+to+merge).")
			return
		}
		authorName := u.Username
		authorEmail := u.Email
		if authorEmail == "" {
			authorEmail = u.Username + "@pocketforge.local"
		}
		mergeSha, err := gitops.MergePR(bare, headRef, pull.TargetBranch, fmt.Sprintf("Merge pull request #%d: %s", pull.Number, pull.Title), authorName, authorEmail, pinned)
		if err != nil {
			log.Printf("merge PR #%d failed: %v", pull.Number, err)
			redirect(w, r, back+"?err="+escapeMsg("Merge+failed:+conflict+or+error.+See+server+log."))
			return
		}
		if err := s.store.SetPullMerged(pull.ID, u.ID, mergeSha); err != nil {
			// Merge IS pushed but DB disagrees — say so loudly, never claim clean success.
			log.Printf("CRITICAL merge PR #%d pushed %s but SetPullMerged failed: %v", pull.Number, mergeSha, err)
			redirect(w, r, back+"?err=Merge+was+pushed+but+recording+it+failed.+Tell+the+admin+(merge+commit+"+mergeSha[:7]+").")
			return
		}
		gitops.CleanupPRRefN(bare, pull.Number)
		_ = s.store.TouchRepo(repo.ID)
		s.fireWebhooks(repo, "pull_request", map[string]any{"event": "pull_request", "action": "merged", "repo": repo.OwnerName + "/" + repo.Name, "number": pull.Number, "merge_commit": mergeSha})
		redirect(w, r, back+"?msg=Merged")
	default:
		http.Error(w, "unknown action", 400)
	}
}

func escapeMsg(s string) string { return strings.ReplaceAll(s, " ", "%20") }

func (s *Server) handleNewPull(w http.ResponseWriter, r *http.Request, repo *store.Repo, u *store.User) {
	bare := s.BarePath(repo)
	targetBranches, _ := gitops.ListBranches(bare)
	// candidate head repos: same repo + forks + repos owned by user that are forks of target
	candidates := []*store.Repo{repo}
	for _, f := range s.listForks(repo) {
		if s.store.CanRead(f, u) {
			candidates = append(candidates, f)
		}
	}
	if u != nil {
		myRepos, _ := s.store.ReposForUser(u.ID)
		for _, mr := range myRepos {
			if mr.ID == repo.ID {
				continue
			}
			dup := false
			for _, c := range candidates {
				if c.ID == mr.ID {
					dup = true
				}
			}
			if !dup {
				candidates = append(candidates, mr)
			}
		}
	}
	// selected params (GET preview or POST)
	q := r.URL.Query()
	baseBranch := q.Get("base_branch")
	headRepoID := q.Get("head_repo_id")
	headBranch := q.Get("head_branch")
	if baseBranch == "" {
		baseBranch = repo.DefaultBranch
	}
	var headRepo *store.Repo
	if r.Method == http.MethodPost {
		s.form(w, r)
		// values may come from form body instead of query
		if v := r.FormValue("base_branch"); v != "" {
			baseBranch = v
		}
		if v := r.FormValue("head_repo_id"); v != "" {
			headRepoID = v
		}
		if v := r.FormValue("head_branch"); v != "" {
			headBranch = v
		}
	} else {
		// also allow form query echo
	}
	headRepoInvalid := false
	if headRepoID == "" {
		headRepo = repo
		headRepoID = fmt.Sprintf("%d", repo.ID)
	} else {
		id, perr := strconv.ParseInt(headRepoID, 10, 64)
		if perr != nil {
			headRepoInvalid = true
			headRepo = repo
		} else if rp, err := s.store.RepoByID(id); err == nil {
			headRepo = rp
		} else {
			// Supplied but nonexistent: NEVER silently retarget to upstream.
			headRepoInvalid = true
			headRepo = repo
		}
	}
	var headBranches []gitops.Branch
	if headRepo != nil {
		headBranches, _ = gitops.ListBranches(s.BarePath(headRepo))
		if headBranch == "" && len(headBranches) > 0 {
			for _, b := range headBranches {
				if b.Name != baseBranch {
					headBranch = b.Name
					break
				}
			}
			if headBranch == "" {
				headBranch = headBranches[0].Name
			}
		}
	}
	data := s.repoViewData(repo, u)
	data["Tab"] = "pulls"
	data["Title"] = "New pull request · " + repo.OwnerName + "/" + repo.Name
	data["TitleInput"] = r.FormValue("title")
	data["BodyInput"] = r.FormValue("body")
	data["HeadRepoInvalid"] = headRepoInvalid
	data["TargetBranches"] = targetBranches
	data["HeadBranches"] = headBranches
	data["Candidates"] = candidates
	data["BaseBranch"] = baseBranch
	data["HeadBranch"] = headBranch
	data["HeadRepo"] = headRepo
	data["HeadRepoID"] = headRepoID

	// preview diff if both branches present (per-user preview ref, cleaned up on return)
	var headRef string
	if headBranch != "" && baseBranch != "" && !headRepoInvalid {
		sameRepo := headRepo != nil && headRepo.ID == repo.ID
		sourceBare := bare
		if headRepo != nil {
			sourceBare = s.BarePath(headRepo)
		}
		// Random per-request preview ref: concurrent tabs/users never share it.
		uid := int64(0)
		if u != nil {
			uid = u.ID
		}
		rnd := make([]byte, 4)
		_, _ = rand.Read(rnd)
		previewRef := fmt.Sprintf("refs/pf/preview-u%d-%x", uid, rnd)
		if ref, err := gitops.EnsurePRRefNamed(bare, sourceBare, headBranch, sameRepo, previewRef); err == nil {
			headRef = ref
			if !sameRepo {
				defer gitops.CleanupPRRefNamed(bare, ref)
			}
			if stat, err := gitops.DiffStat(bare, baseBranch, headRef); err == nil {
				data["DiffStat"] = stat
			}
			if diff, trunc, err := gitops.DiffBetween(bare, baseBranch, headRef, 128<<10); err == nil {
				data["Diff"] = diff
				data["DiffTruncated"] = trunc
			}
		}
		data["HeadRef"] = headRef
	}

	if r.Method == http.MethodPost {
		if u == nil {
			s.requireLogin(w, r)
			return
		}
		if !s.checkCSRF(w, r) {
			return
		}
		// preview-only submit?
		if r.FormValue("action") == "preview" {
			s.render(w, r, "newpull.html", data)
			return
		}
		title := strings.TrimSpace(r.FormValue("title"))
		baseBranch = r.FormValue("base_branch")
		headBranch = r.FormValue("head_branch")
		if title == "" || baseBranch == "" || headBranch == "" {
			data["Err"] = "Title, base and head branches are required."
			s.render(w, r, "newpull.html", data)
			return
		}
		if headRepo == nil || headRepoInvalid {
			data["Err"] = "Invalid head repository."
			s.render(w, r, "newpull.html", data)
			return
		}
		// validate head branch exists in head repo
		if _, err := gitops.HeadSha(s.BarePath(headRepo), headBranch); err != nil {
			data["Err"] = "Head branch not found."
			s.render(w, r, "newpull.html", data)
			return
		}
		// validate base branch exists in target repo (no ghost targets)
		if _, err := gitops.ResolveRef(bare, baseBranch); err != nil {
			data["Err"] = "Base branch not found."
			s.render(w, r, "newpull.html", data)
			return
		}
		if headRepo.ID == repo.ID && headBranch == baseBranch {
			data["Err"] = "Head and base branches are the same."
			s.render(w, r, "newpull.html", data)
			return
		}
		// permissions: can read both target and head; head must be same/fork/owned by author
		eligible := headRepo.ID == repo.ID || (headRepo.ForkedFromID != nil && *headRepo.ForkedFromID == repo.ID) || (headRepo.OwnerKind == "user" && headRepo.OwnerID == u.ID) || s.store.CanWrite(headRepo, u)
		if !eligible {
			data["Err"] = "Head repository is not eligible (must be this repo, a fork of it, or yours)."
			s.render(w, r, "newpull.html", data)
			return
		}
		if s.store.HasOpenPull(repo.ID, headRepo.ID, headBranch, baseBranch) {
			data["Err"] = "An open pull request already exists for these branches."
			s.render(w, r, "newpull.html", data)
			return
		}
		// Preview fetch must have succeeded — never create an unverified PR.
		if headRef == "" {
			data["Err"] = "Could not load the diff for these branches. Click Preview diff again."
			s.render(w, r, "newpull.html", data)
			return
		}
		// Empty / already-contained diffs are rejected (headRef computed in preview above)
		if headRef != "" {
			contained, err := gitops.IsAncestor(bare, headRef, baseBranch)
			if err != nil {
				log.Printf("PR create ancestor check failed: %v", err)
				data["Err"] = "Could not verify the diff. Try Preview diff first."
				s.render(w, r, "newpull.html", data)
				return
			}
			if contained {
				data["Err"] = "No changes: head is already contained in the base branch."
				s.render(w, r, "newpull.html", data)
				return
			}
		}
		pull, err := s.store.CreatePull(repo.ID, headRepo.ID, headBranch, baseBranch, u.ID, title, r.FormValue("body"))
		if err != nil {
			data["Err"] = "Could not create pull request."
			s.render(w, r, "newpull.html", data)
			return
		}
		s.fireWebhooks(repo, "pull_request", map[string]any{"event": "pull_request", "action": "opened", "repo": repo.OwnerName + "/" + repo.Name, "number": pull.Number, "title": pull.Title})
		redirect(w, r, fmt.Sprintf("/%s/%s/pulls/%d", repo.OwnerName, repo.Name, pull.Number))
		return
	}
	s.render(w, r, "newpull.html", data)
}
