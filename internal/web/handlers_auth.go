package web

import (
	"fmt"
	"net/http"
	"strings"

	"pocketforge/internal/store"
)

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	data := map[string]any{"Title": "Home"}
	u := s.currentUser(r)
	recent, _ := s.store.ListPublicRepos(12)
	data["RecentRepos"] = recent
	users, repos := s.store.RepoStats()
	data["UserCount"] = users
	data["RepoCount"] = repos
	if u != nil {
		my, _ := s.store.ReposForUser(u.ID)
		starred, _ := s.store.StarredRepos(u.ID)
		data["MyRepos"] = my
		data["StarredRepos"] = starred
		s.render(w, r, "home.html", data)
		return
	}
	s.render(w, r, "home.html", data)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.render(w, r, "auth.html", map[string]any{"Title": "Sign in", "Mode": "login", "Next": r.URL.Query().Get("next")})
	case http.MethodPost:
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		username := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
		password := r.FormValue("password")
		key := authKey(r, username)
		if s.rateLimited(key) || s.rateLimitedMax("ip|"+clientIP(r), 100) {
			s.render(w, r, "auth.html", map[string]any{"Title": "Sign in", "Mode": "login", "Err": "Too many attempts for this account. Wait a few minutes."})
			return
		}
		u, err := s.store.Authenticate(username, password)
		if err != nil {
			s.noteLoginTry(key)
			s.noteLoginTry("ip|" + clientIP(r))
			s.render(w, r, "auth.html", map[string]any{"Title": "Sign in", "Mode": "login", "Err": "Incorrect username or password."})
			return
		}
		tok, err := s.store.CreateSession(u.ID)
		if err != nil {
			http.Error(w, "session error", 500)
			return
		}
		s.setSession(w, r, tok)
		redirect(w, r, safeLocalPath(r.FormValue("next"), "/"))
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	s.form(w, r)
	if !s.checkCSRF(w, r) {
		return
	}
	for _, c := range r.Cookies() {
		if c.Name == "pf_session" {
			_ = s.store.DeleteSession(c.Value)
		}
	}
	s.clearSession(w)
	redirect(w, r, "/")
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if !s.store.RegistrationOpen() {
			s.render(w, r, "auth.html", map[string]any{"Title": "Sign up", "Mode": "register", "Err": "Registration is closed. Ask the admin for an account."})
			return
		}
		first := s.store.UserCount() == 0
		s.render(w, r, "auth.html", map[string]any{"Title": "Sign up", "Mode": "register", "FirstRun": first})
	case http.MethodPost:
		if !s.store.RegistrationOpen() {
			s.render(w, r, "auth.html", map[string]any{"Title": "Sign up", "Mode": "register", "Err": "Registration is closed."})
			return
		}
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		username := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
		if s.rateLimited(authKey(r, username)) {
			s.render(w, r, "auth.html", map[string]any{"Title": "Sign up", "Mode": "register", "Err": "Too many attempts. Wait a few minutes."})
			return
		}
		email := strings.TrimSpace(r.FormValue("email"))
		password := r.FormValue("password")
		if !validUsername(username) {
			s.noteLoginTry(authKey(r, username))
			s.render(w, r, "auth.html", map[string]any{"Title": "Sign up", "Mode": "register", "Err": "Username: 3–32 chars, lowercase letters, digits, hyphens, starting with a letter."})
			return
		}
		if len(password) < 8 {
			s.noteLoginTry(authKey(r, username))
			s.render(w, r, "auth.html", map[string]any{"Title": "Sign up", "Mode": "register", "Err": "Password must be at least 8 characters."})
			return
		}
		u, err := s.store.Register(username, email, password)
		if err != nil {
			s.noteLoginTry(authKey(r, username))
			if err == store.ErrExists {
				s.render(w, r, "auth.html", map[string]any{"Title": "Sign up", "Mode": "register", "Err": "Could not create that account. The username may already be in use."})
				return
			}
			http.Error(w, "register failed", 500)
			return
		}
		tok, _ := s.store.CreateSession(u.ID)
		s.setSession(w, r, tok)
		if u.IsAdmin {
			redirect(w, r, "/?msg=Welcome+admin.+First+account+is+instance+admin.")
		} else {
			redirect(w, r, "/?msg=Welcome+to+PocketForge.+Fork+any+public+project+to+start+(repo+creation+needs+admin+approval).")
		}
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	u := s.requireLogin(w, r)
	if u == nil {
		return
	}
	switch r.Method {
	case http.MethodGet:
		tokens, _ := s.store.ListTokens(u.ID)
		s.render(w, r, "settings.html", map[string]any{"Title": "Settings", "Profile": u, "Tokens": tokens})
	case http.MethodPost:
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		action := r.FormValue("action")
		switch action {
		case "profile":
			_ = s.store.UpdateProfile(u.ID, r.FormValue("display_name"), r.FormValue("bio"))
			redirect(w, r, "/settings?msg=Profile+saved")
		case "password":
			cur := r.FormValue("current")
			newp := r.FormValue("password")
			if s.rateLimited(authKey(r, u.Username)) {
				redirect(w, r, "/settings?err=Too+many+attempts.+Wait+a+few+minutes.")
				return
			}
			if _, err := s.store.Authenticate(u.Username, cur); err != nil {
				s.noteLoginTry(authKey(r, u.Username))
				redirect(w, r, "/settings?err=Current+password+incorrect")
				return
			}
			if len(newp) < 8 {
				redirect(w, r, "/settings?err=New+password+too+short")
				return
			}
			if err := s.store.SetPassword(u.ID, newp); err != nil {
				redirect(w, r, "/settings?err=Could+not+change+password")
				return
			}
			// Revoke every other session and ALL tokens: a stolen session
			// must not survive a password change.
			curTok, _ := s.validSessionToken(r)
			_ = s.store.RevokeAllSessions(u.ID, curTok)
			_ = s.store.RevokeAllTokens(u.ID)
			redirect(w, r, "/settings?msg=Password+changed.+Other+sessions+and+tokens+revoked.")
		case "token":
			// Minting a token requires re-authentication (hijacked session alone is not enough).
			if s.rateLimited(authKey(r, u.Username)) {
				tokens, _ := s.store.ListTokens(u.ID)
				s.render(w, r, "settings.html", map[string]any{"Title": "Settings", "Profile": u, "Tokens": tokens, "Err": "Too many attempts. Wait a few minutes."})
				return
			}
			if _, err := s.store.Authenticate(u.Username, r.FormValue("current_password")); err != nil {
				s.noteLoginTry(authKey(r, u.Username))
				tokens, _ := s.store.ListTokens(u.ID)
				s.render(w, r, "settings.html", map[string]any{"Title": "Settings", "Profile": u, "Tokens": tokens, "Err": "Current password required to create a token."})
				return
			}
			name := strings.TrimSpace(r.FormValue("name"))
			if name == "" {
				name = "token"
			}
			plain, err := s.store.CreateTokenScope(u.ID, name, r.FormValue("scope"))
			if err != nil {
				http.Error(w, "token error", 500)
				return
			}
			tokens, _ := s.store.ListTokens(u.ID)
			s.render(w, r, "settings.html", map[string]any{"Title": "Settings", "Profile": u, "Tokens": tokens, "NewToken": plain})
		case "revoke":
			var id int64
			fmt.Sscanf(r.FormValue("token_id"), "%d", &id)
			_ = s.store.RevokeToken(u.ID, id)
			redirect(w, r, "/settings?msg=Token+revoked")
		default:
			http.Error(w, "unknown action", 400)
		}
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	u := s.requireLogin(w, r)
	if u == nil {
		return
	}
	if !u.IsAdmin {
		http.Error(w, "admin only", 403)
		return
	}
	if r.Method == http.MethodPost {
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		act := r.FormValue("action")
		// Step-up re-authentication for privilege-granting actions: a stolen
		// admin session alone must not mint a persistent second admin.
		if act == "toggle_admin" || act == "create_user" || act == "toggle_create" || act == "registration" {
			if s.rateLimited(authKey(r, u.Username)) {
				redirect(w, r, "/admin?err=Too+many+attempts.+Wait+a+few+minutes.")
				return
			}
			if _, err := s.store.Authenticate(u.Username, r.FormValue("admin_password")); err != nil {
				s.noteLoginTry(authKey(r, u.Username))
				redirect(w, r, "/admin?err=Current+admin+password+required+for+this+action")
				return
			}
		}
		switch act {
		case "toggle_create":
			var id int64
			fmt.Sscanf(r.FormValue("user_id"), "%d", &id)
			target, err := s.store.UserByID(id)
			if err == nil {
				_ = s.store.SetCanCreate(id, !target.CanCreateRepo)
			}
			redirect(w, r, "/admin?msg=Updated")
			return
		case "toggle_admin":
			var id int64
			fmt.Sscanf(r.FormValue("user_id"), "%d", &id)
			if id == u.ID {
				redirect(w, r, "/admin?err=You+cannot+demote+yourself")
				return
			}
			target, err := s.store.UserByID(id)
			if err == nil {
				_ = s.store.SetAdmin(id, !target.IsAdmin)
			}
			redirect(w, r, "/admin?msg=Updated")
			return
		case "registration":
			cur := s.store.RegistrationOpen()
			v := "1"
			if cur {
				v = "0"
			}
			_ = s.store.SetSetting("registration_open", v)
			redirect(w, r, "/admin?msg=Registration+toggled")
			return
		case "create_user":
			username := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
			if !validUsername(username) || len(r.FormValue("password")) < 8 {
				redirect(w, r, "/admin?err=Invalid+username+or+short+password")
				return
			}
			cc := r.FormValue("can_create") == "1"
			if _, err := s.store.CreateUserByAdmin(username, r.FormValue("email"), r.FormValue("password"), cc); err != nil {
				redirect(w, r, "/admin?err=Could+not+create+user")
				return
			}
			redirect(w, r, "/admin?msg=User+created")
			return
		}
		http.Error(w, "unknown action", 400)
		return
	}
	users, _ := s.store.ListUsers()
	s.render(w, r, "admin.html", map[string]any{
		"Title": "Admin", "Users": users, "RegistrationOpen": s.store.RegistrationOpen(),
	})
}

func (s *Server) handleNewOrg(w http.ResponseWriter, r *http.Request) {
	u := s.requireLogin(w, r)
	if u == nil {
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.render(w, r, "org.html", map[string]any{"Title": "New organization", "Mode": "new"})
	case http.MethodPost:
		s.form(w, r)
		if !s.checkCSRF(w, r) {
			return
		}
		// Org creation must not mint repo-creation rights: gate it like repos.
		if !u.IsAdmin && !u.CanCreateRepo {
			s.render(w, r, "org.html", map[string]any{"Title": "New organization", "Mode": "new", "Err": "Creating organizations needs admin approval (same as repositories)."})
			return
		}
		if orgs, _ := s.store.OrgsForUser(u.ID); len(orgs) >= 20 {
			s.render(w, r, "org.html", map[string]any{"Title": "New organization", "Mode": "new", "Err": "Organization limit (20) reached."})
			return
		}
		name := strings.ToLower(strings.TrimSpace(r.FormValue("name")))
		if !validUsername(name) {
			s.render(w, r, "org.html", map[string]any{"Title": "New organization", "Mode": "new", "Err": "Invalid org name."})
			return
		}
		// user or org name collision?
		if _, err := s.store.UserByUsername(name); err == nil {
			s.render(w, r, "org.html", map[string]any{"Title": "New organization", "Mode": "new", "Err": "Name taken by a user."})
			return
		}
		org, err := s.store.CreateOrg(name, u.ID)
		if err != nil {
			s.render(w, r, "org.html", map[string]any{"Title": "New organization", "Mode": "new", "Err": "Name taken."})
			return
		}
		redirect(w, r, "/"+org.Name+"?msg=Organization+created")
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	name := strings.ToLower(r.PathValue("owner"))
	// manual parse (PathValue unused with own router): use URL path
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) == 1 {
		name = parts[0]
	}
	// org?
	if org, err := s.store.OrgByName(name); err == nil {
		repos, _ := s.store.ReposByOwnerName(org.Name)
		// filter private org repos to readable
		var visible []*store.Repo
		cur := s.currentUser(r)
		for _, rp := range repos {
			if s.store.CanRead(rp, cur) {
				visible = append(visible, rp)
			}
		}
		members, roles, _ := s.store.ListOrgMembers(org.ID)
		if cur == nil {
			members, roles = nil, nil // roster hidden from anonymous callers
		}
		isAdmin := false
		if cur != nil && (cur.IsAdmin || s.store.OrgRole(org.ID, cur.ID) == "admin") {
			isAdmin = true
		}
		s.render(w, r, "profile.html", map[string]any{
			"Title": "@" + org.Name, "IsOrg": true, "Org": org, "Repos": visible,
			"Members": members, "Roles": roles, "IsOrgAdmin": isAdmin, "ProfileName": org.Name,
		})
		return
	}
	user, err := s.store.UserByUsername(name)
	if err != nil {
		http.Error(w, "user not found", 404)
		return
	}
	repos, _ := s.store.ReposByOwnerName(user.Username)
	var visible []*store.Repo
	cur := s.currentUser(r)
	for _, rp := range repos {
		if s.store.CanRead(rp, cur) {
			visible = append(visible, rp)
		}
	}
	starred, _ := s.store.StarredRepos(user.ID)
	var visStarred []*store.Repo
	for _, rp := range starred {
		if s.store.CanRead(rp, cur) {
			visStarred = append(visStarred, rp)
		}
	}
	s.render(w, r, "profile.html", map[string]any{
		"Title": "@" + user.Username, "IsOrg": false, "ProfileUser": user, "Repos": visible,
		"Starred": visStarred, "ProfileName": user.Username,
	})
}

func (s *Server) handleOrgMembers(w http.ResponseWriter, r *http.Request, urlPath string) {
	// /orgs/{name}/members
	parts := strings.Split(strings.Trim(urlPath, "/"), "/")
	if len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	org, err := s.store.OrgByName(parts[1])
	if err != nil {
		http.NotFound(w, r)
		return
	}
	u := s.requireLogin(w, r)
	if u == nil {
		return
	}
	if !u.IsAdmin && s.store.OrgRole(org.ID, u.ID) != "admin" {
		http.Error(w, "org admin only", 403)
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
	username := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
	target, err := s.store.UserByUsername(username)
	if err != nil {
		redirect(w, r, "/"+org.Name+"?err=User+not+found")
		return
	}
	// Promoting to org admin is a privilege grant: require step-up re-auth.
	if r.FormValue("role") == "admin" {
		if s.rateLimited(authKey(r, u.Username)) {
			redirect(w, r, "/"+org.Name+"?err=Too+many+attempts.+Wait+a+few+minutes.")
			return
		}
		if _, err := s.store.Authenticate(u.Username, r.FormValue("admin_password")); err != nil {
			s.noteLoginTry(authKey(r, u.Username))
			redirect(w, r, "/"+org.Name+"?err=Your+password+is+required+to+grant+org+admin.")
			return
		}
	}
	_ = s.store.AddOrgMember(org.ID, target.ID, r.FormValue("role"))
	redirect(w, r, "/"+org.Name+"?msg=Member+added")
}
