package web

import (
	"fmt"
	"html/template"
	"net/http"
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
	if u.IsAdmin || u.CanCreateRepo {
		return true
	}
	if ownerKind == "org" && s.store.OrgRole(ownerID, u.ID) == "admin" {
		return true
	}
	return false
}

func (s *Server) handleNewRepo(w http.ResponseWriter, r *http.Request) {
	u := s.requireLogin(w, r)
	if u == nil {
		return
	}
	switch r.Method {
	case http.MethodGet:
		orgs, _ := s.store.OrgsForUser(u.ID)
		s.render(w, r, "newrepo.html", map[string]any{
			"Title": "New repository", "Orgs": orgs, "CanCreate": s.canCreateRepoFor(u, "user", u.ID),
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
			_ = s.store.DeleteRepo(repo.ID)
			http.Error(w, "git init failed: "+err.Error(), 500)
			return
		}
		if r.FormValue("initialize") == "1" {
			_ = gitops.CreateInitialCommit(bare, repo.Name, desc, u.Username, u.Email)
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
		forked, err := s.store.CreateRepo(ownerKind, ownerID, name, repo.Description, vis, &repo.ID)
		if err != nil {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/fork?err=Name+taken+in+your+account")
			return
		}
		if err := gitops.CopyBare(s.BarePath(repo), s.BarePath(forked)); err != nil {
			_ = s.store.DeleteRepo(forked.ID)
			http.Error(w, "fork copy failed: "+err.Error(), 500)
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
	_, _ = s.store.ToggleStar(repo.ID, u.ID)
	back := r.FormValue("back")
	if back == "" || !strings.HasPrefix(back, "/") {
		back = "/" + repo.OwnerName + "/" + repo.Name
	}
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
	s.renderRepoTree(w, r, repo, repo.DefaultBranch, "")
}

func (s *Server) renderRepoTree(w http.ResponseWriter, r *http.Request, repo *store.Repo, branch, subpath string) {
	u := s.currentUser(r)
	bare := s.BarePath(repo)
	data := s.repoViewData(repo, u)
	data["Title"] = repo.OwnerName + "/" + repo.Name
	data["Branch"] = branch
	data["Subpath"] = subpath
	data["CloneHost"] = r.Host

	branches, _ := gitops.ListBranches(bare)
	data["Branches"] = branches
	data["IsEmpty"] = gitops.IsEmpty(bare)

	if !data["IsEmpty"].(bool) {
		// branch fallback: if requested branch missing use default
		exists := false
		for _, b := range branches {
			if b.Name == branch {
				exists = true
			}
		}
		if !exists && len(branches) > 0 {
			branch = branches[0].Name
			data["Branch"] = branch
		}
		entries, err := gitops.Tree(bare, branch, subpath)
		if err != nil {
			// path may be a file — redirect to blob
			if subpath != "" {
				// check if it's a file
				if _, ferr := gitops.ShowFileLimited(bare, branch, subpath, 1); ferr == nil {
					redirect(w, r, fmt.Sprintf("/%s/%s/blob/%s/%s", repo.OwnerName, repo.Name, branch, subpath))
					return
				}
			}
			data["TreeError"] = err.Error()
			data["Entries"] = []gitops.Entry{}
		} else {
			data["Entries"] = entries
		}
		// latest commit on branch
		if commits, err := gitops.Log(bare, branch, 1, 0); err == nil && len(commits) > 0 {
			data["LatestCommit"] = commits[0]
		}
		// README at root (or in subpath if none)
		base := subpath
		_ = base
		// only fetch README for root view to save phone CPU
		if subpath == "" {
			for _, e := range entries {
				if e.Type == "blob" && strings.EqualFold(e.Name, "README.md") {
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
	branch := rest[1]
	subpath := strings.Join(rest[2:], "/")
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
	branch := rest[1]
	filepathQS := strings.Join(rest[2:], "/")
	if cp, okc := cleanSubpath(filepathQS); okc {
		filepathQS = cp
	} else {
		http.Error(w, "bad path", 400)
		return
	}
	bare := s.BarePath(repo)
	data := s.repoViewData(repo, s.currentUser(r))
	data["Title"] = filepathQS + " · " + repo.OwnerName + "/" + repo.Name
	data["Branch"] = branch
	data["FilePath"] = filepathQS
	branches, _ := gitops.ListBranches(bare)
	// fallback branch
	found := false
	for _, b := range branches {
		if b.Name == branch {
			found = true
		}
	}
	if !found && len(branches) > 0 {
		branch = branches[0].Name
		data["Branch"] = branch
	}
	data["Branches"] = branches
	data["Dir"] = path.Dir(filepathQS)

	const limit = 2 << 20
	content, err := gitops.ShowFileLimited(bare, branch, filepathQS, limit)
	if err != nil {
		http.Error(w, "file not found", 404)
		return
	}
	data["FileSize"] = len(content)
	data["Truncated"] = len(content) >= limit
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
	branch := repo.DefaultBranch
	if len(rest) >= 2 {
		branch = rest[1]
	}
	if q := r.URL.Query().Get("branch"); q != "" {
		branch = q
	}
	page := atoiDefault(r.URL.Query().Get("page"), 1)
	if page < 1 {
		page = 1
	}
	bare := s.BarePath(repo)
	branches, _ := gitops.ListBranches(bare)
	commits, _ := gitops.Log(bare, branch, 30, (page-1)*30)
	data := s.repoViewData(repo, s.currentUser(r))
	data["Title"] = "Commits · " + repo.OwnerName + "/" + repo.Name
	data["Branch"] = branch
	data["Branches"] = branches
	data["Commits"] = commits
	data["Page"] = page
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
		if bname == "" || bname == repo.DefaultBranch {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/branches?err=Cannot+delete+default+branch")
			return
		}
		_, stderr, err := runGitForWeb(bare, "update-ref", "-d", "refs/heads/"+bname)
		_ = stderr
		if err != nil {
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
			_ = s.store.UpdateRepo(repo.ID, desc, vis, defb)
			_ = gitops.SetHead(s.BarePath(repo), defb)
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
			url := strings.TrimSpace(r.FormValue("url"))
			if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=Webhook+URL+must+be+http(s)")
				return
			}
			_ = s.store.CreateWebhook(repo.ID, url, r.FormValue("secret"), r.FormValue("events"))
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?msg=Webhook+added")
			return
		case "hook_delete":
			var id int64
			fmt.Sscanf(r.FormValue("hook_id"), "%d", &id)
			_ = s.store.DeleteWebhook(id)
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?msg=Webhook+deleted")
			return
		case "delete":
			if strings.TrimSpace(r.FormValue("confirm")) != repo.Name {
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/settings?err=Type+the+repository+name+to+confirm")
				return
			}
			bare := s.BarePath(repo)
			_ = s.store.DeleteRepo(repo.ID)
			_ = os.RemoveAll(bare)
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
	diff, trunc, err := gitops.DiffBetween(bare, base, head, 256<<10)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	data := s.repoViewData(repo, s.currentUser(r))
	data["Title"] = "Compare · " + repo.OwnerName + "/" + repo.Name
	data["Base"] = base
	data["Head"] = head
	data["Diff"] = diff
	data["DiffTruncated"] = trunc
	s.render(w, r, "compare.html", data)
}

// ---------- archive downloads ----------

func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) {
	repo, ok := s.loadRepo(w, r, owner, name)
	if !ok {
		return
	}
	// rest: archive, {ref}.tar.gz | {ref}.zip
	if len(rest) < 2 {
		http.Error(w, "bad archive ref", 400)
		return
	}
	file := rest[1]
	var format, ref string
	if strings.HasSuffix(file, ".tar.gz") {
		format, ref = "tar.gz", strings.TrimSuffix(file, ".tar.gz")
	} else if strings.HasSuffix(file, ".zip") {
		format, ref = "zip", strings.TrimSuffix(file, ".zip")
	} else {
		http.Error(w, "format must be .zip or .tar.gz", 400)
		return
	}
	if !regexp.MustCompile(`^[A-Za-z0-9._/-]+$`).MatchString(ref) || strings.Contains(ref, "..") {
		http.Error(w, "bad ref", 400)
		return
	}
	pipe, err := gitops.Archive(s.BarePath(repo), ref, format)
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
			_ = s.store.DeleteRelease(repo.ID, tag)
			_ = gitops.DeleteTag(bare, tag)
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/releases?msg=Release+deleted")
			return
		}
		tag := strings.TrimSpace(r.FormValue("tag"))
		if !tagRe.MatchString(tag) || strings.Contains(tag, "..") {
			redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/releases?err=Invalid+tag")
			return
		}
		target := strings.TrimSpace(r.FormValue("target"))
		if target == "" {
			target = repo.DefaultBranch
		}
		// create git tag if missing
		if !gitops.RefExists(bare, "refs/tags/"+tag) {
			if err := gitops.CreateTag(bare, tag, target); err != nil {
				redirect(w, r, "/"+repo.OwnerName+"/"+repo.Name+"/releases?err="+err.Error())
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
