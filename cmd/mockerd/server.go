package main

import (
	"bytes"
	"cmp"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
)

//go:embed templates static
var assets embed.FS

// savedNotice is shown after a form post. The mockup accepts every form and
// discards its contents.
const savedNotice = "Mockup only — no data was saved."

// link is a resolved navigation target.
type link struct {
	Label string
	Path  string
}

type directoryEntry struct {
	Title   string
	Path    string
	Purpose string
}

type directorySection struct {
	Name    string
	Entries []directoryEntry
}

// view is the data passed to every template.
type view struct {
	Page      page
	Tabs      []link
	Notice    string
	Directory []directorySection // set only for the index page
}

type server struct {
	mux       *http.ServeMux
	paths     map[string]string // page name to route path
	templates map[string]*template.Template
	tabs      map[string][]link
	directory []directorySection
}

// newServer parses every template and registers every route. It fails if the
// page table and the templates disagree.
func newServer() (*server, error) {
	s := &server{
		mux:       http.NewServeMux(),
		paths:     make(map[string]string, len(pages)),
		templates: make(map[string]*template.Template, len(pages)),
		tabs:      make(map[string][]link, len(tabSets)),
	}
	for _, p := range pages {
		if _, dup := s.paths[p.Name]; dup {
			return nil, fmt.Errorf("page %q: defined twice", p.Name)
		}
		s.paths[p.Name] = p.Path
	}

	for name, set := range tabSets {
		for _, t := range set {
			path, err := s.url(t.Page)
			if err != nil {
				return nil, fmt.Errorf("tab set %q: %w", name, err)
			}
			s.tabs[name] = append(s.tabs[name], link{Label: t.Label, Path: path})
		}
	}

	for _, name := range directorySections {
		section := directorySection{Name: name}
		for _, p := range pages {
			if p.Section == name {
				section.Entries = append(section.Entries, directoryEntry{
					Title:   p.Title,
					Path:    p.Path,
					Purpose: cmp.Or(p.Purpose, defaultPurpose),
				})
			}
		}
		s.directory = append(s.directory, section)
	}

	layout, err := template.New("layout.gohtml").
		Funcs(template.FuncMap{"url": s.url}).
		ParseFS(assets, "templates/layout.gohtml")
	if err != nil {
		return nil, err
	}
	for _, p := range pages {
		if p.Tabs != "" && s.tabs[p.Tabs] == nil {
			return nil, fmt.Errorf("page %q: unknown tab set %q", p.Name, p.Tabs)
		}
		t, err := template.Must(layout.Clone()).ParseFS(assets, "templates/pages/"+p.Name+".gohtml")
		if err != nil {
			return nil, fmt.Errorf("page %q: %w", p.Name, err)
		}
		s.templates[p.Name] = t

		// "/" would match every path, so the index is pinned to the exact root.
		pattern := p.Path
		if pattern == "/" {
			pattern = "/{$}"
		}
		s.mux.HandleFunc("GET "+pattern, s.show(p))
		s.mux.HandleFunc("POST "+pattern, s.submit(p))
	}
	if _, ok := s.templates["not-found"]; !ok {
		return nil, fmt.Errorf("page %q: missing", "not-found")
	}

	static, err := fs.Sub(assets, "static")
	if err != nil {
		return nil, err
	}
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	s.mux.HandleFunc("/", s.notFound)

	return s, nil
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// url returns the route path of the named page. Templates call it for every
// link, so pages never hard-code each other's paths.
func (s *server) url(name string) (string, error) {
	path, ok := s.paths[name]
	if !ok {
		return "", fmt.Errorf("no page named %q", name)
	}
	return path, nil
}

// show renders a page.
func (s *server) show(p page) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var notice string
		if r.URL.Query().Get("notice") == "saved" {
			notice = savedNotice
		}
		s.render(w, http.StatusOK, p, notice)
	}
}

// submit accepts a form post, discards it, and redirects back to the page
// with a notice.
func (s *server) submit(p page) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, p.Path+"?notice=saved", http.StatusSeeOther)
	}
}

// notFound renders the mockup's own "Page not found" screen for unknown paths.
func (s *server) notFound(w http.ResponseWriter, r *http.Request) {
	for _, p := range pages {
		if p.Name == "not-found" {
			s.render(w, http.StatusNotFound, p, "")
			return
		}
	}
}

func (s *server) render(w http.ResponseWriter, status int, p page, notice string) {
	v := view{Page: p, Tabs: s.tabs[p.Tabs], Notice: notice}
	if p.Name == "index" {
		v.Directory = s.directory
	}
	// Render to a buffer so a template error cannot leave a half-written page.
	var buf bytes.Buffer
	if err := s.templates[p.Name].Execute(&buf, v); err != nil {
		log.Printf("mockerd: render %s: %v", p.Name, err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}
