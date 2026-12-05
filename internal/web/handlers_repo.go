package web

import (
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"

	"pocketforge/internal/gitops"
	"pocketforge/internal/markdown"
	"pocketforge/internal/store"
)

// ---------- repo create / fork ----------

func (s *Server) canCreateRepoFor(u *store.User, ownerKind string, ownerID int64) bool {
	if u == nil {
		return false
	}
	if ownerKind == "org" {
		// Org-owned creation requires org admin (or instance admin) —
		// the personal can_create flag alone must NEVER create repos
		// inside someone else's org.
		if u.IsAdmin {
			return true
		}
		if ownerID <= 0 {
			return false
		}
		if _, err := s.store.OrgByID(ownerID); err != nil {
			return false
		}
		return s.store.OrgRole(ownerID, u.ID) == "admin"
	}
	return u.IsAdmin || u.CanCreateRepo
}

// resolveBranchSegs resolves the longest prefix of segs that is an existing
// branch (branches may contain slashes: feature/login). Returns branch and
// the remaining path segments.
func resolveBranchSegs(bare string, segs []string) (string, []string, bool) {
	branches, err := gitops.ListBranches(bare)
	if err != nil {
		return "", segs, false
	}
	set := map[string]bool{}
	for _, b := range branches {
		set[b.Name] = true
	}
	for n := len(segs); n >= 1; n-- {
		cand := strings.Join(segs[:n], "/")
		if set[cand] {
			return cand, segs[n:], true
		}
	}
	return "", segs, false
}

func (s *Server) handleNewRepo(w http.ResponseWriter, r *http.Request) {
	u := s.requireLogin(w, r)
	if u == nil {
		return
	}
	switch r.Method {
	case http.MethodGet:
		orgs, _ := s.store.OrgsForUser(u.ID)
		canAny := s.canCreateRepoFor(u, "user", u.ID)
		for _, o := range orgs {
			if s.store.OrgRole(o.ID, u.ID) == "admin" {
				canAny = true
			}
		}
		s.render(w, r, "newrepo.html", map[string]any{
			"Title": "New repository", "Orgs": orgs, "CanCreate": canAny,
		})
	case http.MethodPost:
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		name := strings.TrimSpace(r.FormValue("name"))
		desc := strings.TrimSpace(r.FormValue("description"))
		vis := r.FormValue("visibility")
		ownerKind := r.FormValue("owner_kind")
		var ownerID int64 = u.ID
		if ownerKind == "org" {
			var oid int64
			fmt.Sscanf(r.FormValue("owner_id"), "%d", &oid)
			ownerID = oid
			ownerKind = "org"
		} else {
			ownerKind = "user"
		}
		if !validRepoName(name) {
			redirect(w, r, "/new?err=Invalid+repository+name")
			return
		}
		if !s.canCreateRepoFor(u, ownerKind, ownerID) {
			redirect(w, r, "/new?err=You+need+admin+approval+to+create+repositories+(forking+is+allowed)")
			return
		}
		repo, err := s.store.CreateRepo(ownerKind, ownerID, name, desc, vis, nil)
		if err != nil {
			redirect(w, r, "/new?err=Repository+name+taken+or+invalid")
			return
		}
		bare := s.BarePath(repo)
		if err := gitops.InitBare(bare); err != nil {
			log.Printf("git init bare failed: %v", err)
			_ = s.store.DeleteRepo(repo.ID)
			http.Error(w, "could not create repository storage", 500)
			return
		}
		if r.FormValue("initialize") == "1" {
			if err := gitops.CreateInitialCommit(bare, repo.Name, desc, u.Username, u.Email); err != nil {
				log.Printf("initial commit failed: %v", err)
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"?err=Repository+created+but+initial+commit+failed+(see+server+log)")
				return
			}
			_ = s.store.TouchRepo(repo.ID)
		}
		redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"?msg=Repository+created")
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleFork(w http.ResponseWriter, r *http.Request) {
	// owner/repo from URL
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	repo, ok := s.loadRepo(w, r, parts[0], parts[1])
	if !ok {
		return
	}
	u := s.requireLogin(w, r)
	if u == nil {
		return
	}
	switch r.Method {
	case http.MethodGet:
		orgs, _ := s.store.OrgsForUser(u.ID)
		s.render(w, r, "newrepo.html", map[string]any{
			"Title": "Fork " + repo.Name, "IsFork": true, "Source": repo, "Orgs": orgs, "CanCreate": true,
		})
	case http.MethodPost:
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" {
			name = repo.Name
		}
		if !validRepoName(name) {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/fork?err=Invalid+name")
			return
		}
		ownerKind, ownerID := "user", u.ID
		if r.FormValue("owner_kind") == "org" {
			var oid int64
			fmt.Sscanf(r.FormValue("owner_id"), "%d", &oid)
			if s.store.OrgRole(oid, u.ID) != "admin" && !u.IsAdmin {
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/fork?err=Org+admin+only")
				return
			}
			ownerKind, ownerID = "org", oid
		}
		vis := repo.Visibility
		if r.FormValue("visibility") == "public" || r.FormValue("visibility") == "private" {
			// a fork can be stricter (private) but not looser than source
			if !(repo.Visibility == "public" && r.FormValue("visibility") == "private") && r.FormValue("visibility") != repo.Visibility {
				vis = repo.Visibility
			} else {
				vis = r.FormValue("visibility")
			}
		}
		if mine, _ := s.store.ReposForUser(u.ID); len(mine) >= 500 {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/fork?err=Repository+limit+(500)+reached")
			return
		}
		forkDesc := r.FormValue("description")
		if strings.TrimSpace(forkDesc) == "" {
			forkDesc = repo.Description
		}
		forked, err := s.store.CreateRepo(ownerKind, ownerID, name, forkDesc, vis, &repo.ID)
		if err != nil {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/fork?err=Name+taken+in+your+account")
			return
		}
		if err := gitops.CopyBare(s.BarePath(repo), s.BarePath(forked)); err != nil {
			log.Printf("fork copy failed: %v", err)
			_ = s.store.DeleteRepo(forked.ID)
			http.Error(w, "fork copy failed", 500)
			return
		}
		// preserve default branch
		_ = s.store.UpdateRepo(forked.ID, forked.Description, forked.Visibility, gitops.DefaultBranch(s.BarePath(repo)))
		// fire webhook on source? fork event to source owner hooks
		s.fireWebhooks(repo, "fork", map[string]any{"event": "fork", "repo": repo.OwnerName + "/" + repo.Name, "forked_by": u.Username})
		redirect(w, r, "/"+forked.OwnerName+"/"+forked.Name+"?msg=Forked")
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleStar(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	repo, ok := s.loadRepo(w, r, parts[0], parts[1])
	if !ok {
		return
	}
	u := s.requireLogin(w, r)
	if u == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	s.form(w, r)
	if !s.checkCSRF(w, r) {
		return
	}
	if _, err := s.store.ToggleStar(repo.ID, u.ID); err != nil {
		log.Printf("star toggle failed: %v", err)
	}
	back := safeLocalPath(r.FormValue("back"), "/"+repo.OwnerName+"/"+repo.Name)
	redirect(w, r, back)
}

// ---------- viewing code ----------

func (s *Server) repoViewData(repo *store.Repo, u *store.User) map[string]any {
	m := map[string]any{
		"Repo":            repo,
		"CanWrite":        s.store.CanWrite(repo, u),
		"CanAdmin":        s.store.CanAdmin(repo, u),
		"Starred":         u != nil && s.store.IsStarred(repo.ID, u.ID),
		"CloneURL":        "",
		"Tab":             "code",
		"IsFork":          repo.ForkedFromID != nil,
		"ForkSourceOwner": "",
		"ForkSourceName":  "",
	}
	if repo.ForkedFromID != nil {
		if src, err := s.store.RepoByID(*repo.ForkedFromID); err == nil {
			m["ForkSourceOwner"] = src.OwnerName
			m["ForkSourceName"] = src.Name
		}
	}
	return m
}

func (s *Server) handleRepoHome(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	repo, ok := s.loadRepo(w, r, parts[0], parts[1])
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	branch := repo.DefaultBranch
	if q := r.URL.Query().Get("branch"); q != "" {
		branch = q
	}
	s.renderRepoTree(w, r, repo, branch, "")
}

func (s *Server) renderRepoTree(w http.ResponseWriter, r *http.Request, repo *store.Repo, branch, subpath string) {
	u := s.currentUser(r)
	bare := s.BarePath(repo)
	data := s.repoViewData(repo, u)
	data["Title"] = repo.OwnerName + "/" + repo.Name
	data["Branch"] = branch
	data["Subpath"] = subpath
	data["CloneHost"] = r.Host
	scheme := "http"
	if reqSecure(r) {
		scheme = "https"
	}
	data["CloneURL"] = fmt.Sprintf("%s://%s/%s/%s.git", scheme, r.Host, repo.OwnerName, repo.Name)
	// breadcrumbs + parent for subpath views
	if subpath != "" {
		segs := strings.Split(subpath, "/")
		type crumb struct{ Name, Path string }
		var crumbs []crumb
		acc := ""
		for _, sg := range segs {
			acc = strings.TrimPrefix(acc+"/"+sg, "/")
			crumbs = append(crumbs, crumb{Name: sg, Path: acc})
		}
		data["Crumbs"] = crumbs
		parent := path.Dir(subpath)
		if parent == "." {
			parent = ""
		}
		data["ParentPath"] = parent
	}

	branches, _ := gitops.ListBranches(bare)
	data["Branches"] = branches
	data["IsEmpty"] = gitops.IsEmpty(bare)

	if !data["IsEmpty"].(bool) {
		exists := false
		for _, b := range branches {
			if b.Name == branch {
				exists = true
			}
		}
		if !exists && len(branches) > 0 {
			// Visible error instead of silently showing another branch's files.
			data["TreeError"] = "Branch not found: " + branch
			data["Entries"] = []gitops.Entry{}
			s.render(w, r, "repo.html", data)
			return
		}
		entries, err := gitops.Tree(bare, branch, subpath)
		if err != nil {
			// path may be a file — redirect to blob (properly escaped)
			if subpath != "" {
				if _, ferr := gitops.ShowFileLimited(bare, branch, subpath, 1); ferr == nil {
					u := &url.URL{Path: fmt.Sprintf("/%s/%s/blob/%s/%s", repo.OwnerName, repo.Name, branch, subpath)}
					redirect(w, r, u.String())
					return
				}
			}
			data["TreeError"] = "Path not found: " + subpath
			data["Entries"] = []gitops.Entry{}
		} else {
			data["Entries"] = entries
		}
		// latest commit on branch
		if commits, err := gitops.Log(bare, branch, 1, 0); err == nil && len(commits) > 0 {
			data["LatestCommit"] = commits[0]
		}
		// README at root (common name variants; root only to save phone CPU)
		if subpath == "" {
			for _, e := range entries {
				ln := strings.ToLower(e.Name)
				if e.Type == "blob" && (ln == "readme.md" || ln == "readme" || ln == "readme.markdown" || ln == "readme.rst" || ln == "readme.txt") {
					if content, err := gitops.ShowFile(bare, branch, e.Name); err == nil {
						data["ReadmeHTML"] = template.HTML(markdown.Render(string(content)))
					}
					break
				}
			}
		}
	}
	s.render(w, r, "repo.html", data)
}

func (s *Server) handleRepoTree(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	// rest = ["src", branch, path...]
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	if len(rest) < 2 {
		redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name)
		return
	}
	// Longest-existing-branch resolution handles branches with slashes.
	branch, remaining, resolved := resolveBranchSegs(s.BarePath(repo), rest[1:])
	subpath := strings.Join(remaining, "/")
	if !resolved {
		branch = rest[1]
		if len(rest) > 2 {
			subpath = strings.Join(rest[2:], "/")
		} else {
			subpath = ""
		}
	}
	if cp, okc := cleanSubpath(subpath); okc {
		subpath = cp
	} else {
		http.Error(w, "bad path", 400)
		return
	}
	if r.Method == http.MethodGet && r.URL.Query().Get("branch") != "" {
		branch = r.URL.Query().Get("branch")
	}
	s.renderRepoTree(w, r, repo, branch, subpath)
}

func (s *Server) handleRepoFile(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	if len(rest) < 3 {
		http.Error(w, "bad file path", 400)
		return
	}
	bare := s.BarePath(repo)
	branch, remaining, resolved := resolveBranchSegs(bare, rest[1:])
	if !resolved || len(remaining) == 0 {
		http.Error(w, "branch or file not found", 404)
		return
	}
	filepathQS := strings.Join(remaining, "/")
	if cp, okc := cleanSubpath(filepathQS); okc {
		filepathQS = cp
	} else {
		http.Error(w, "bad path", 400)
		return
	}
	data := s.repoViewData(repo, s.currentUser(r))
	data["Title"] = filepathQS + " · " + repo.OwnerName + "/" + repo.Name
	data["Branch"] = branch
	data["FilePath"] = filepathQS
	branches, _ := gitops.ListBranches(bare)
	data["Branches"] = branches
	data["Dir"] = path.Dir(filepathQS)

	const limit = 2 << 20
	content, truncated, err := gitops.ShowFileLimitedTrunc(bare, branch, filepathQS, limit)
	data["Truncated"] = truncated
	if err != nil {
		http.Error(w, "file not found", 404)
		return
	}
	data["FileSize"] = len(content)
	// binary check
	isBin := false
	probe := content
	if len(probe) > 8192 {
		probe = probe[:8192]
	}
	for _, b := range probe {
		if b == 0 {
			isBin = true
			break
		}
	}
	data["IsBinary"] = isBin
	if !isBin {
		data["Content"] = string(content)
		// line count for template
		data["Lines"] = strings.Count(string(content), "\n") + 1
	}
	// last commit touching file (approx: log -- path via gitops.Log doesn't support path; skip)
	s.render(w, r, "file.html", data)
}

func (s *Server) handleRepoCommits(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	bare := s.BarePath(repo)
	branch := repo.DefaultBranch
	if len(rest) >= 2 {
		// longest-branch-prefix (branches with slashes)
		if b, _, ok := resolveBranchSegs(bare, rest[1:]); ok {
			branch = b
		} else {
			branch = strings.Join(rest[1:], "/")
		}
	}
	if q := r.URL.Query().Get("branch"); q != "" {
		branch = q
	}
	if !validRefName(branch) && branch != repo.DefaultBranch {
		// still allow resolution check below to 404 with a clean message
	}
	branches, _ := gitops.ListBranches(bare)
	branchExists := len(branches) == 0
	for _, b := range branches {
		if b.Name == branch {
			branchExists = true
		}
	}
	if !branchExists {
		http.Error(w, "branch not found", 404)
		return
	}
	page := atoiDefault(r.URL.Query().Get("page"), 1)
	if page < 1 {
		page = 1
	}
	// Fetch one extra to know whether an "Older" page exists.
	fetched, _ := gitops.Log(bare, branch, 31, (page-1)*30)
	hasNext := len(fetched) > 30
	commits := fetched
	if hasNext {
		commits = fetched[:30]
	}
	data := s.repoViewData(repo, s.currentUser(r))
	data["Title"] = "Commits · " + repo.OwnerName + "/" + repo.Name
	data["Branch"] = branch
	data["Branches"] = branches
	data["Commits"] = commits
	data["Page"] = page
	data["HasNext"] = hasNext
	s.render(w, r, "commits.html", data)
}

const emptyTreeHash = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

func (s *Server) handleRepoCommit(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	if len(rest) < 2 {
		http.Error(w, "missing sha", 400)
		return
	}
	sha := rest[1]
	if !regexp.MustCompile(`^[a-fA-F0-9]{7,40}$`).MatchString(sha) {
		http.Error(w, "bad sha", 400)
		return
	}
	bare := s.BarePath(repo)
	commit, body, err := gitops.CommitInfo(bare, sha)
	if err != nil {
		http.Error(w, "commit not found", 404)
		return
	}
	base := emptyTreeHash
	if commit.Parents != "" {
		base = strings.Fields(commit.Parents)[0]
	}
	diff, truncated, _ := gitops.DiffBetween(bare, base, commit.Sha, 512<<10)
	stat, _ := gitops.DiffStat(bare, base, commit.Sha)
	data := s.repoViewData(repo, s.currentUser(r))
	data["Title"] = commit.Short + " · " + repo.OwnerName + "/" + repo.Name
	data["Commit"] = commit
	data["CommitBody"] = body
	data["Diff"] = diff
	data["DiffTruncated"] = truncated
	data["DiffStat"] = stat
	s.render(w, r, "commit.html", data)
}

func (s *Server) handleBranches(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	bare := s.BarePath(repo)
	if r.Method == http.MethodPost {
		u := s.requireLogin(w, r)
		if u == nil {
			return
		}
		if !s.store.CanWrite(repo, u) {
			http.Error(w, "forbidden", 403)
			return
		}
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		bname := r.FormValue("branch")
		if bname == "" || bname == repo.DefaultBranch || !validRefName(bname) {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/branches?err=Cannot+delete+that+branch")
			return
		}
		if s.store.HasOpenPullForBranch(repo.ID, bname, true) || s.store.HasOpenPullForBranch(repo.ID, bname, false) {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/branches?err=Branch+is+used+by+an+open+pull+request")
			return
		}
		_, stderr, err := runGitForWeb(bare, "update-ref", "-d", "refs/heads/"+bname)
		if err != nil {
			log.Printf("branch delete failed: %v %s", err, stderr)
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/branches?err=Delete+failed")
			return
		}
		redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/branches?msg=Branch+deleted")
		return
	}
	branches, _ := gitops.ListBranches(bare)
	data := s.repoViewData(repo, s.currentUser(r))
	data["Title"] = "Branches · " + repo.OwnerName + "/" + repo.Name
	data["Branches"] = branches
	s.render(w, r, "branches.html", data)
}

func runGitForWeb(bare string, args ...string) (string, string, error) {
	// local thin wrapper to avoid importing os/exec here repeatedly
	return execGit(bare, args...)
}

// ---------- settings / collaborators / webhooks / delete ----------

func (s *Server) handleRepoSettings(w http.ResponseWriter, r *http.Request, owner, name string) {
	repoPtr, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	u := s.requireLogin(w, r)
	if u == nil {
		return
	}
	if !s.store.CanAdmin(repoPtr, u) {
		http.Error(w, "admin permission required", 403)
		return
	}
	repo := repoPtr
	if r.Method == http.MethodPost {
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		switch r.FormValue("action") {
		case "general":
			desc := strings.TrimSpace(r.FormValue("description"))
			vis := r.FormValue("visibility")
			defb := strings.TrimSpace(r.FormValue("default_branch"))
			if defb == "" {
				defb = repo.DefaultBranch
			}
			if !validRefName(defb) {
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=Invalid+default+branch")
				return
			}
			bare := s.BarePath(repo)
			if !gitops.IsEmpty(bare) && !gitops.RefExists(bare, "refs/heads/"+defb) {
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=Default+branch+does+not+exist")
				return
			}
			if err := s.store.UpdateRepo(repo.ID, desc, vis, defb); err != nil {
				log.Printf("repo update failed: %v", err)
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=Save+failed")
				return
			}
			if !gitops.IsEmpty(bare) {
				if err := gitops.SetHead(bare, defb); err != nil {
					log.Printf("set HEAD failed: %v", err)
					redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=Saved+but+HEAD+update+failed")
					return
				}
			}
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?msg=Saved")
			return
		case "collab_add":
			username := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
			target, err := s.store.UserByUsername(username)
			if err != nil {
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=User+not+found")
				return
			}
			_ = s.store.AddCollaborator(repo.ID, target.ID, r.FormValue("permission"))
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?msg=Collaborator+added")
			return
		case "collab_remove":
			var uid int64
			fmt.Sscanf(r.FormValue("user_id"), "%d", &uid)
			_ = s.store.RemoveCollaborator(repo.ID, uid)
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?msg=Removed")
			return
		case "hook_add":
			urlStr := strings.TrimSpace(r.FormValue("url"))
			if err := validateWebhookURL(urlStr); err != nil {
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=Webhook+URL+rejected+(must+be+http(s)+to+a+public+address)")
				return
			}
			url := urlStr
			_ = s.store.CreateWebhook(repo.ID, url, r.FormValue("secret"), r.FormValue("events"))
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?msg=Webhook+added")
			return
		case "hook_delete":
			var id int64
			fmt.Sscanf(r.FormValue("hook_id"), "%d", &id)
			_ = s.store.DeleteWebhook(repo.ID, id)
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?msg=Webhook+deleted")
			return
		case "delete":
			if strings.TrimSpace(r.FormValue("confirm")) != repo.Name {
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=Type+the+repository+name+to+confirm")
				return
			}
			bare := s.BarePath(repo)
			if err := s.store.DeleteRepo(repo.ID); err != nil {
				log.Printf("repo delete failed: %v", err)
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=Delete+failed")
				return
			}
			if err := os.RemoveAll(bare); err != nil {
				log.Printf("repo dir remove failed: %v", err)
			}
			redirect(w, r, "/"+repo.OwnerName+"?msg=Repository+deleted")
			return
		}
		http.Error(w, "unknown action", 400)
		return
	}
	collabs, perms, _ := s.store.ListCollaborators(repo.ID)
	hooks, _ := s.store.ListWebhooks(repo.ID)
	branches, _ := gitops.ListBranches(s.BarePath(repo))
	data := s.repoViewData(repo, u)
	data["Title"] = "Settings · " + repo.OwnerName + "/" + repo.Name
	data["Collaborators"] = collabs
	data["CollabPerms"] = perms
	data["Webhooks"] = hooks
	data["Branches"] = branches
	s.render(w, r, "reposettings.html", data)
}

// ---------- compare (PR preview helper) ----------

func (s *Server) handleCompare(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	// /compare/{base}...{head}  (same repo only shortcut; PR form is main flow)
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	if len(rest) < 2 {
		http.Error(w, "bad compare", 400)
		return
	}
	spec := strings.Join(rest[1:], "/")
	parts := strings.Split(spec, "...")
	if len(parts) != 2 {
		http.Error(w, "use base...head", 400)
		return
	}
	base, head := parts[0], parts[1]
	bare := s.BarePath(repo)
	if !validRefName(base) || !validRefName(head) {
		http.Error(w, "bad ref in compare", 400)
		return
	}
	if _, err := gitops.ResolveRef(bare, base); err != nil {
		http.Error(w, "base ref not found: "+base, 404)
		return
	}
	if _, err := gitops.ResolveRef(bare, head); err != nil {
		http.Error(w, "head ref not found: "+head, 404)
		return
	}
	diff, trunc, err := gitops.DiffBetween(bare, base, head, 256<<10)
	if err != nil {
		log.Printf("compare diff failed: %v", err)
		http.Error(w, "compare failed", 400)
		return
	}
	stat, _ := gitops.DiffStat(bare, base, head)
	data := s.repoViewData(repo, s.currentUser(r))
	data["Title"] = "Compare · " + repo.OwnerName + "/" + repo.Name
	data["Base"] = base
	data["Head"] = head
	data["Diff"] = diff
	data["DiffTruncated"] = trunc
	data["DiffStat"] = stat
	s.render(w, r, "compare.html", data)
}

// ---------- archive downloads ----------

func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	// rest: archive, {ref}.tar.gz | {ref}.zip — ref may contain slashes, so
	// join all remaining segments before stripping the suffix.
	if len(rest) < 2 {
		http.Error(w, "bad archive ref", 400)
		return
	}
	file := strings.Join(rest[1:], "/")
	var format, ref string
	if strings.HasSuffix(file, ".tar.gz") {
		format, ref = "tar.gz", strings.TrimSuffix(file, ".tar.gz")
	} else if strings.HasSuffix(file, ".zip") {
		format, ref = "zip", strings.TrimSuffix(file, ".zip")
	} else {
		http.Error(w, "format must be .zip or .tar.gz", 400)
		return
	}
	if !validRefName(ref) && !regexp.MustCompile(`^[a-fA-F0-9]{7,40}$`).MatchString(ref) {
		http.Error(w, "bad ref", 400)
		return
	}
	bare := s.BarePath(repo)
	// Verify the ref EXISTS before committing to a 200 download response.
	if _, err := gitops.ResolveRef(bare, ref); err != nil {
		http.Error(w, "ref not found", 404)
		return
	}
	pipe, err := gitops.Archive(bare, ref, format)
	if err != nil {
		http.Error(w, "archive failed", 500)
		return
	}
	defer pipe.Close()
	ctype := "application/zip"
	if format == "tar.gz" {
		ctype = "application/gzip"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s-%s.%s", repo.Name, ref, format))
	_, _ = copyBuffer(w, pipe)
}

// ---------- releases ----------

func (s *Server) handleReleases(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	bare := s.BarePath(repo)
	u := s.currentUser(r)
	if r.Method == http.MethodPost {
		if u == nil {
			s.requireLogin(w, r)
			return
		}
		if !s.store.CanWrite(repo, u) {
			http.Error(w, "forbidden", 403)
			return
		}
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		action := r.FormValue("action")
		if action == "delete" {
			tag := r.FormValue("tag")
			if validRefName(tag) {
				_ = s.store.DeleteRelease(repo.ID, tag)
				_ = gitops.DeleteTag(bare, tag)
			}
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/releases?msg=Release+deleted")
			return
		}
		tag := strings.TrimSpace(r.FormValue("tag"))
		if !validRefName(tag) {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/releases?err=Invalid+tag")
			return
		}
		target := strings.TrimSpace(r.FormValue("target"))
		if target == "" {
			target = repo.DefaultBranch
		}
		if _, err := gitops.ResolveRef(bare, target); err != nil {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/releases?err=Target+branch+or+commit+not+found")
			return
		}
		// create git tag if missing
		if !gitops.RefExists(bare, "refs/tags/"+tag) {
			if err := gitops.CreateTag(bare, tag, target); err != nil {
				log.Printf("create tag failed: %v", err)
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/releases?err=Could+not+create+tag")
				return
			}
		}
		if _, err := s.store.CreateRelease(repo.ID, u.ID, tag, r.FormValue("name"), r.FormValue("notes")); err != nil {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/releases?err=Release+exists+or+failed")
			return
		}
		s.fireWebhooks(repo, "release", map[string]any{"event": "release", "repo": repo.OwnerName + "/" + repo.Name, "tag": tag})
		redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/releases?msg=Release+created")
		return
	}
	releases, _ := s.store.ListReleases(repo.ID)
	tags, _ := gitops.ListTags(bare)
	data := s.repoViewData(repo, u)
	data["Title"] = "Releases · " + repo.OwnerName + "/" + repo.Name
	data["Releases"] = releases
	data["Tags"] = tags
	data["CanWrite"] = s.store.CanWrite(repo, u)
	s.render(w, r, "releases.html", data)
}
