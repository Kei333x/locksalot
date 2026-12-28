package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// dictionaries reads the two tables of ui/it.js: the texts of the page and the engine's messages.
func dictionaries(t *testing.T) (page, app map[string]string) {
	t.Helper()
	page, app = map[string]string{}, map[string]string{}
	entry := regexp.MustCompile(`^  ("(?:[^"\\]|\\.)*"): ("(?:[^"\\]|\\.)*"),$`)
	var table map[string]string
	for i, line := range strings.Split(readUI(t, "it.js"), "\n") {
		switch {
		case strings.HasPrefix(line, "const IT = {"):
			table = page
		case strings.HasPrefix(line, "const IT_APP = {"):
			table = app
		case line == "};":
			table = nil
		case table != nil && strings.TrimSpace(line) != "":
			m := entry.FindStringSubmatch(line)
			if m == nil {
				t.Fatalf("it.js:%d: not a \"key\": \"value\", line: %s", i+1, line)
			}
			var k, v string
			if json.Unmarshal([]byte(m[1]), &k) != nil || json.Unmarshal([]byte(m[2]), &v) != nil {
				t.Fatalf("it.js:%d: invalid text", i+1)
			}
			if _, dup := table[k]; dup {
				t.Errorf("it.js:%d: %q is there twice", i+1, k)
			}
			table[k] = v
		}
	}
	if len(page) < 100 || len(app) < 50 {
		t.Fatalf("it.js: only %d and %d entries read", len(page), len(app))
	}
	return page, app
}

func readUI(t *testing.T, name string) string {
	t.Helper()
	b, err := uiFS.ReadFile("ui/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTranslationsKeepPlaceholders(t *testing.T) {
	page, app := dictionaries(t)
	hole := regexp.MustCompile(`\{\w\}`)
	for name, table := range map[string]map[string]string{"IT": page, "IT_APP": app, "italian": italian} {
		for k, v := range table {
			a, b := hole.FindAllString(k, -1), hole.FindAllString(v, -1)
			slices.Sort(a)
			slices.Sort(b)
			if v == "" || !slices.Equal(a, b) {
				t.Errorf("%s: %q has the wrong placeholders: %q", name, k, v)
			}
			if strings.HasSuffix(k, ": ") != strings.HasSuffix(v, ": ") {
				t.Errorf("%s: %q must end like its key: %q", name, k, v)
			}
		}
	}
}

// Every text of the page has a translation, and no translation is left over.
func TestPageIsTranslated(t *testing.T) {
	page, _ := dictionaries(t)
	used := map[string]bool{}
	need := func(where, text string) {
		used[text] = true
		if _, ok := page[text]; !ok {
			t.Errorf("%s: %q has no Italian text", where, text)
		}
	}

	src := regexp.MustCompile(`(?s)<svg.*?</svg>`).ReplaceAllString(readUI(t, "index.html"), "")
	_, body, _ := strings.Cut(src, "<body>")
	same := []string{"Locksalot", "0\u00a0B/s", "English", "Italiano"}
	for _, m := range regexp.MustCompile(`>([^<]+)<`).FindAllStringSubmatch(body, -1) {
		if text := strings.Trim(html.UnescapeString(m[1]), " \r\n\t"); text != "" && !slices.Contains(same, text) {
			need("index.html", text)
		}
	}
	for _, m := range regexp.MustCompile(`\s(?:title|placeholder|aria-label)="([^"]*)"`).FindAllStringSubmatch(body, -1) {
		need("index.html", html.UnescapeString(m[1]))
	}
	for _, m := range regexp.MustCompile(`\b[TN]\(("(?:[^"\\]|\\.)*")`).FindAllStringSubmatch(readUI(t, "app.js"), -1) {
		var text string
		if err := json.Unmarshal([]byte(m[1]), &text); err != nil {
			t.Fatal(err)
		}
		need("app.js", text)
	}
	for k := range page {
		if !used[k] {
			t.Errorf("it.js: %q is no longer used", k)
		}
	}
}

// Every sentence written in Go is in a dictionary, or is listed here because nobody reads it.
func TestGoMessagesAreTranslated(t *testing.T) {
	_, app := dictionaries(t)
	var keys []string
	for k := range app {
		keys = append(keys, regexp.MustCompile(`\{\w\}`).Split(k, -1)...)
	}
	for k := range italian {
		keys = append(keys, k)
	}
	notShown := []string{
		// Answers to requests that do not come from the window.
		"invalid host", "invalid origin", "cross-site request", "unauthorized user",
		"missing or invalid token", "invalid content type", "invalid or expired link",
		// Handled inside the app.
		"GetAdaptersAddresses: buffer", "invalid TCP table", "connection not found",
		"cannot read the TCP table", "not a regular file", "client stopped: ",
		"moved to Locksalot.txt",
		"invalid IP",
		// Registry names.
		`Software\Microsoft\Windows\Windows Error Reporting\ExcludedApplications`,
		"URL:Magnet link", "URL Protocol",
	}
	technical := regexp.MustCompile(`^(default-src|media-src|--|\(function|application/|text/|Locksalot, the new name of SirThor)`)
	sentence := regexp.MustCompile(`[A-Za-z']+ [A-Za-z0-9']+`)
	verb := regexp.MustCompile(`"?%[\w.]+"?`)

	files, _ := filepath.Glob("*.go")
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "lang.go" {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		var check func(n ast.Node) bool
		text := func(s string) {
			if slices.Contains(notShown, s) || technical.MatchString(s) {
				return
			}
			for _, part := range verb.Split(s, -1) {
				part = strings.Trim(part, `" `)
				if !sentence.MatchString(part) {
					continue
				}
				checked++
				if !slices.ContainsFunc(keys, func(k string) bool { return strings.Contains(k, part) }) {
					t.Errorf("%s: %q has no Italian text", name, part)
				}
			}
		}
		check = func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ImportSpec:
				return false
			case *ast.Field:
				return n.Tag == nil // struct tags are not texts
			case *ast.BinaryExpr:
				if s, ok := joined(n); ok {
					text(s)
					return false
				}
			case *ast.BasicLit:
				if s, ok := joined(n); ok {
					text(s)
				}
			}
			return true
		}
		ast.Inspect(f, check)
	}
	if checked < 80 {
		t.Errorf("only %d texts found: the search no longer works", checked)
	}
}

// joined returns the text of a string literal, or of literals added together.
func joined(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		a, okA := joined(e.X)
		b, okB := joined(e.Y)
		return a + b, okA && okB && e.Op == token.ADD
	}
	return "", false
}

// The texts Windows draws are looked up whole: tr, fatal and the refusals of a second instance.
func TestTr(t *testing.T) {
	t.Cleanup(func() { setLanguage("") })
	tests := []struct{ lang, in, want string }{
		{"", "Exit", "Exit"},
		{"it", "Exit", "Esci"},
		{"it", "The magnet link was not added: not a magnet link", "Il link magnet non è stato aggiunto: non è un link magnet"},
		{"it", "Data folder not available: Accesso negato.", "Cartella dei dati non disponibile: Accesso negato."},
		{"it", `C:\x: unknown`, `C:\x: unknown`},
		{"xx", "Exit", "Exit"},
	}
	for _, tt := range tests {
		setLanguage(tt.lang)
		if got := tr(tt.in); got != tt.want {
			t.Errorf("tr(%q) in %q = %q, want %q", tt.in, tt.lang, got, tt.want)
		}
	}
	calls := regexp.MustCompile(`\b(?:tr|fatal)\(("(?:[^"\\]|\\.)*")(?:\)| \+ err)`)
	found := 0
	for _, name := range []string{"main.go", "tray.go", "server.go"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range calls.FindAllStringSubmatch(string(b), -1) {
			s, _ := strconv.Unquote(m[1])
			found++
			if _, ok := italian[s]; !ok {
				t.Errorf("%s: %q has no Italian text", name, s)
			}
		}
	}
	if found < 7 {
		t.Errorf("only %d texts found: the search no longer works", found)
	}
}

func TestLanguageIsSavedAndServed(t *testing.T) {
	t.Cleanup(func() { setLanguage("") })
	ts := newTestServer(t, "", nil)
	first := func() string {
		code, body := ts.do(t, nil, http.MethodGet, "/", nil)
		if code != http.StatusOK || !strings.Contains(body, `<h1 class="brand"`) {
			t.Fatalf("GET / = %d", code)
		}
		return regexp.MustCompile(`<html lang="\w*">`).FindString(body)
	}
	if got := first(); got != `<html lang="en">` {
		t.Errorf("a new install starts with %s", got)
	}
	// The page must load even while the engine is busy restarting the client.
	ts.srv.eng.mu.Lock()
	defer ts.srv.eng.mu.Unlock()
	st := ts.srv.eng.st
	for _, tt := range []struct{ code, saved, page string }{
		{"it", "it", `<html lang="it">`},
		{`"><script>`, "", `<html lang="en">`},
		{"it", "it", `<html lang="it">`},
		{"", "", `<html lang="en">`},
	} {
		s := defaultSettings()
		s.Language = tt.code
		s.normalize()
		if err := st.saveSettings(s); err != nil {
			t.Fatal(err)
		}
		setLanguage(s.Language)
		if got := savedLanguage(st); got != tt.saved {
			t.Errorf("%q: saved as %q", tt.code, got)
		}
		if got := first(); got != tt.page {
			t.Errorf("%q: the page starts with %s", tt.code, got)
		}
	}
	if code, body := ts.do(t, nil, http.MethodGet, "/it.js", nil); code != http.StatusOK || !strings.Contains(body, "IT_APP") {
		t.Errorf("GET /it.js = %d", code)
	}
	if err := os.WriteFile(st.settingsPath(), []byte("{damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := savedLanguage(st); got != "" {
		t.Errorf("damaged settings: %q", got)
	}
	if _, err := os.Stat(st.settingsPath()); err != nil {
		t.Error("reading the language moved the damaged settings: loadSettings must find them")
	}
}

// Changing the language alone must not restart the client, or every connection would drop.
func TestLanguageDoesNotRestartTheClient(t *testing.T) {
	a := defaultSettings()
	b := a
	b.Language = langItalian
	if a.networkKey() != b.networkKey() {
		t.Error("the language is part of the network settings")
	}
}
