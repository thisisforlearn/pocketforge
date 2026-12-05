package web

import (
	"net/http"
	"strings"
)

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path != "/" {
		path = strings.TrimSuffix(path, "/")
	}
	if path == "/static/style.css" {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(staticCSS)
		return
	}
	if path == "/favicon.ico" {
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><rect width="100" height="100" rx="20" fill="#1a1d21"/><text x="50" y="68" font-size="52" text-anchor="middle" fill="#ff7847" font-family="monospace">pf</text></svg>`))
		return
	}
	if strings.HasPrefix(path, "/api/") {
		s.routeAPI(w, r, path)
		return
	}
	// git smart HTTP ONLY for exact service paths — a repo file literally
	// named x.git/... must not be hijacked into the git handler.
	if segs := strings.Split(strings.Trim(path, "/"), "/"); len(segs) == 3 && strings.HasSuffix(segs[1], ".git") &&
		(segs[2] == "info" || segs[2] == "git-upload-pack" || segs[2] == "git-receive-pack") {
		// info/refs arrives as /owner/repo.git/info/refs (4 segments) — handled below too
		s.handleGitHTTP(w, r, path)
		return
	}
	if segs := strings.Split(strings.Trim(path, "/"), "/"); len(segs) == 4 && strings.HasSuffix(segs[1], ".git") && segs[2] == "info" && segs[3] == "refs" {
		s.handleGitHTTP(w, r, path)
		return
	}
	// exact top-level
	switch path {
	case "/":
		s.handleHome(w, r)
		return
	case "/login":
		s.handleLogin(w, r)
		return
	case "/logout":
		s.handleLogout(w, r)
		return
	case "/register":
		s.handleRegister(w, r)
		return
	case "/explore":
		s.handleExplore(w, r)
		return
	case "/new":
		s.handleNewRepo(w, r)
		return
	case "/settings":
		s.handleSettings(w, r)
		return
	case "/admin":
		s.handleAdmin(w, r)
		return
	case "/orgs/new":
		s.handleNewOrg(w, r)
		return
	}
	if path == "/healthz" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
		return
	}
	// /orgs/{name}/members (POST add member)
	if strings.HasPrefix(path, "/orgs/") && strings.HasSuffix(path, "/members") {
		s.handleOrgMembers(w, r, path)
		return
	}

	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) == 1 && segs[0] != "" {
		// user/org profile
		s.handleProfile(w, r)
		return
	}
	if len(segs) >= 2 {
		owner, repoName := segs[0], segs[1]
		rest := segs[2:]
		if len(rest) == 0 {
			s.handleRepoHome(w, r)
			return
		}
		switch rest[0] {
		case "src":
			s.handleRepoTree(w, r, owner, repoName, rest)
		case "blob":
			s.handleRepoFile(w, r, owner, repoName, rest)
		case "raw":
			s.handleRepoRaw(w, r, owner, repoName, rest)
		case "commits":
			s.handleRepoCommits(w, r, owner, repoName, rest)
		case "commit":
			s.handleRepoCommit(w, r, owner, repoName, rest)
		case "branches":
			s.handleBranches(w, r, owner, repoName, rest)
		case "issues":
			s.handleIssues(w, r, owner, repoName, rest)
		case "pulls":
			s.handlePulls(w, r, owner, repoName, rest)
		case "releases":
			s.handleReleases(w, r, owner, repoName, rest)
		case "settings":
			s.handleRepoSettings(w, r, owner, repoName)
		case "star":
			s.handleStar(w, r)
		case "fork":
			s.handleFork(w, r)
		case "archive":
			s.handleArchive(w, r, owner, repoName, rest)
		case "compare":
			s.handleCompare(w, r, owner, repoName, rest)
		default:
			http.Error(w, "not found", 404)
		}
		return
	}
	http.Error(w, "not found", 404)
}
