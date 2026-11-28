package main

// page describes one screen of the mockup. Name is the stable identifier that
// templates pass to the url function; Path is where the server routes it.
type page struct {
	Name    string
	Path    string
	Title   string
	Section string // directory group, also shown in the breadcrumb
	Purpose string // directory description; empty means defaultPurpose
	Public  bool   // rendered with the signed-out header
	Tabs    string // key into tabSets; empty means no tab bar
}

const defaultPurpose = "Workflow or state preview"

// directorySections lists the groups on the mockup directory, in display order.
var directorySections = []string{"Public", "Signed in", "Player", "Gamemaster", "Administrator", "System"}

// tab is one entry in a tab bar. Page is the name of the page it links to.
type tab struct {
	Label string
	Page  string
}

var tabSets = map[string][]tab{
	"player": {
		{"Current turn", "player"},
		{"Turn history", "history"},
		{"Resources", "resources"},
	},
	"gm": {
		{"Turn dashboard", "gm"},
		{"Turns", "gm-turns"},
		{"Players", "gm-players"},
		{"Content", "gm-content"},
		{"Settings", "gm-settings"},
	},
	"admin": {
		{"Overview", "admin"},
		{"Accounts", "accounts"},
		{"Games", "games"},
		{"Roles", "roles"},
		{"Invitations", "invitations"},
		{"Storage", "storage"},
		{"Audit", "audit"},
		{"Settings", "settings"},
	},
}

// pages is every screen in the mockup, in directory order. Each entry has a
// matching template in templates/pages/<Name>.gohtml.
var pages = []page{
	{Name: "index", Path: "/", Title: "PBeM Exchange · Mockup directory", Section: "Prototype"},
	{Name: "login", Path: "/login", Title: "Sign in", Section: "Public", Purpose: "Email/password login; no public registration.", Public: true},
	{Name: "accept-invite", Path: "/invitations/accept", Title: "Accept invitation", Section: "Public", Purpose: "New account or existing membership acceptance.", Public: true},
	{Name: "reset", Path: "/password/reset", Title: "Reset password", Section: "Public", Purpose: "Non-enumerating recovery form.", Public: true},
	{Name: "new-password", Path: "/password/new", Title: "Choose a new password", Section: "Public", Purpose: "Single-use password reset token.", Public: true},
	{Name: "invalid-link", Path: "/invalid-link", Title: "Invitation or reset link unavailable", Section: "Public", Purpose: "Expired or revoked token.", Public: true},
	{Name: "signed-out", Path: "/signed-out", Title: "Signed out", Section: "Public", Public: true},
	{Name: "dashboard", Path: "/dashboard", Title: "My Games", Section: "Signed in", Purpose: "Mixed-role landing page."},
	{Name: "profile", Path: "/account", Title: "My account", Section: "Signed in"},
	{Name: "change-password", Path: "/account/password", Title: "Change password", Section: "Signed in"},
	{Name: "sessions", Path: "/account/sessions", Title: "Active sessions", Section: "Signed in"},
	{Name: "player", Path: "/game", Title: "Olympia — G4", Section: "Player", Tabs: "player"},
	{Name: "delete-file", Path: "/game/orders/delete", Title: "Delete order file", Section: "Player"},
	{Name: "player-locked", Path: "/game/locked", Title: "Olympia — G4 · Locked turn", Section: "Player", Tabs: "player"},
	{Name: "player-empty", Path: "/game/empty", Title: "Olympia — G4 · Awaiting orders", Section: "Player", Tabs: "player"},
	{Name: "history", Path: "/game/history", Title: "Turn history", Section: "Player", Tabs: "player"},
	{Name: "history-turn", Path: "/game/history/turn", Title: "Turn 16 · Historical files", Section: "Player", Tabs: "player"},
	{Name: "resources", Path: "/game/resources", Title: "Game resources", Section: "Player", Tabs: "player"},
	{Name: "retired", Path: "/game/retired", Title: "Retired membership", Section: "Player"},
	{Name: "gm", Path: "/gm", Title: "Manage Olympia — G4", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-turns", Path: "/gm/turns", Title: "Manage turns", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-turn-edit", Path: "/gm/turns/edit", Title: "Configure turn", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-lock", Path: "/gm/turns/lock", Title: "Lock turn 17", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-locked", Path: "/gm/turns/locked", Title: "Turn 17 · Processing", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-reopen", Path: "/gm/turns/reopen", Title: "Reopen turn", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-submission", Path: "/gm/submissions", Title: "Faction 104 · Submissions", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-export", Path: "/gm/export", Title: "Export orders", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-import", Path: "/gm/import", Title: "Import reports", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-import-error", Path: "/gm/import/error", Title: "Import validation errors", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-import-preview", Path: "/gm/import/preview", Title: "Review report import", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-staged", Path: "/gm/staged", Title: "Staged reports", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-publish", Path: "/gm/publish", Title: "Publish turn results", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-turn-history", Path: "/gm/turns/history", Title: "Published turn", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-correction", Path: "/gm/correction", Title: "Correct published report", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-players", Path: "/gm/players", Title: "Manage players", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-invite", Path: "/gm/players/invite", Title: "Invite player", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-player-edit", Path: "/gm/players/edit", Title: "Manage membership", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-content", Path: "/gm/content", Title: "Manage game content", Section: "Gamemaster", Tabs: "gm"},
	{Name: "gm-settings", Path: "/gm/settings", Title: "Game settings", Section: "Gamemaster", Tabs: "gm"},
	{Name: "admin", Path: "/admin", Title: "Site administration", Section: "Administrator", Tabs: "admin"},
	{Name: "accounts", Path: "/admin/accounts", Title: "Accounts", Section: "Administrator", Tabs: "admin"},
	{Name: "account-invite", Path: "/admin/accounts/invite", Title: "Invite account", Section: "Administrator", Tabs: "admin"},
	{Name: "account-edit", Path: "/admin/accounts/edit", Title: "Manage account", Section: "Administrator", Tabs: "admin"},
	{Name: "admin-reset", Path: "/admin/accounts/reset", Title: "Initiate password reset", Section: "Administrator", Tabs: "admin"},
	{Name: "games", Path: "/admin/games", Title: "Games", Section: "Administrator", Tabs: "admin"},
	{Name: "game-edit", Path: "/admin/games/edit", Title: "Create or edit game", Section: "Administrator", Tabs: "admin"},
	{Name: "roles", Path: "/admin/roles", Title: "Role management", Section: "Administrator", Tabs: "admin"},
	{Name: "invitations", Path: "/admin/invitations", Title: "Invitations", Section: "Administrator", Tabs: "admin"},
	{Name: "storage", Path: "/admin/storage", Title: "Storage and retention", Section: "Administrator", Tabs: "admin"},
	{Name: "audit", Path: "/admin/audit", Title: "Audit log", Section: "Administrator", Tabs: "admin"},
	{Name: "settings", Path: "/admin/settings", Title: "Site settings", Section: "Administrator", Tabs: "admin"},
	{Name: "forbidden", Path: "/forbidden", Title: "Access denied", Section: "System"},
	{Name: "not-found", Path: "/not-found", Title: "Page not found", Section: "System"},
	{Name: "upload-error", Path: "/upload-error", Title: "Upload could not be completed", Section: "System"},
}
