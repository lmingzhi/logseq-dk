package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestServer(t *testing.T, allowWrite bool) (*server, string) {
	t.Helper()
	root := t.TempDir()
	graph := filepath.Join(root, "00-main")
	if err := os.MkdirAll(filepath.Join(graph, "pages"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(graph, "journals"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(graph, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(graph, "logseq"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(graph, "1Password.opvault"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"pages/hello.md":              "hello world",
		"journals/2026_12_18.md":      "journal",
		"logseq/config.edn":           "{:preferred-format :markdown}",
		"assets/pic.png":              "PNGDATA",
		"1Password.opvault/secret.md": "secret",
		"pages/ignored.txt":            "ignored",
	}
	for rel, content := range files {
		p := filepath.Join(graph, filepath.FromSlash(rel))
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	static := filepath.Join(root, "static")
	if err := os.MkdirAll(static, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(static, "index.html"), []byte("<html>index</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &server{
		staticDir:  static,
		graphRoot:  graph,
		graphName:  "00-main",
		allowWrite: allowWrite,
	}, graph
}

func TestOpenDirFilters(t *testing.T) {
	s, _ := newTestServer(t, false)
	req := httptest.NewRequest(http.MethodGet, "/api/fs/open-dir", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	var resp struct {
		Path  string      `json:"path"`
		Files []fileEntry `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Path != "00-main" {
		t.Fatalf("unexpected path %q", resp.Path)
	}
	if len(resp.Files) != 3 {
		t.Fatalf("expected 3 files, got %d: %+v", len(resp.Files), resp.Files)
	}
	for _, f := range resp.Files {
		if strings.Contains(f.Path, "1Password") || strings.Contains(f.Path, "ignored.txt") {
			t.Fatalf("sensitive/ignored file leaked: %s", f.Path)
		}
	}
}

func TestPathEscapeRejected(t *testing.T) {
	s, _ := newTestServer(t, false)
	for _, p := range []string{"../etc/passwd", "/etc/passwd", "pages/../../x"} {
		if _, err := s.resolvePath(p, false); err == nil {
			t.Fatalf("expected reject for %q", p)
		}
	}
	for _, p := range []string{"1Password.opvault/secret.md", ".claude/a.md", ".note_index.sqlite", "logseq/.recycle/x.md"} {
		if _, err := s.resolvePath(p, false); err == nil {
			t.Fatalf("expected denied for %q", p)
		}
	}
}

func TestSymlinkEscapeRejected(t *testing.T) {
	s, graph := newTestServer(t, false)
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(graph, "pages", "link.md")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if _, err := s.resolvePath("pages/link.md", false); err == nil {
		t.Fatal("expected symlink escape rejection")
	}
}

func TestReadOnlyWriteForbidden(t *testing.T) {
	s, _ := newTestServer(t, false)
	for _, ep := range []string{"/api/fs/write-file", "/api/fs/mkdir", "/api/fs/unlink", "/api/fs/rename", "/api/fs/copy"} {
		req := httptest.NewRequest(http.MethodPost, ep, strings.NewReader(`{"path":"pages/x.md","content":"x"}`))
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s expected 403, got %d", ep, rec.Code)
		}
	}
	// Also test /api/fs/write-file specifically with a path that exists
	req := httptest.NewRequest(http.MethodPost, "/api/fs/write-file", strings.NewReader(`{"path":"pages/hello.md","content":"new"}`))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("write expected 403, got %d", rec.Code)
	}
}

func TestWriteReadAndRecycle(t *testing.T) {
	s, graph := newTestServer(t, true)
	body := `{"path":"pages/new.md","content":"hello 世界"}`
	req := httptest.NewRequest(http.MethodPost, "/api/fs/write-file", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("write status=%d body=%s", rec.Code, rec.Body.String())
	}
	var writeResp struct {
		OK    bool  `json:"ok"`
		Path  string `json:"path"`
		Mtime int64  `json:"mtime"`
		Size  int64  `json:"size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &writeResp); err != nil {
		t.Fatal(err)
	}
	if !writeResp.OK || writeResp.Path != "pages/new.md" || writeResp.Mtime <= 0 || writeResp.Size == 0 {
		t.Fatalf("unexpected write response: %+v", writeResp)
	}
	got, err := os.ReadFile(filepath.Join(graph, "pages", "new.md"))
	if err != nil || string(got) != "hello 世界" {
		t.Fatalf("file content mismatch: %q err=%v", string(got), err)
	}
	// read-file
	req = httptest.NewRequest(http.MethodGet, "/api/fs/read-file?path=pages/new.md", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello 世界" {
		t.Fatalf("read failed: %d %q", rec.Code, rec.Body.String())
	}
	// unlink -> logseq/.recycle/<flattened>
	req = httptest.NewRequest(http.MethodPost, "/api/fs/unlink", strings.NewReader(`{"path":"pages/new.md"}`))
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlink status=%d body=%s", rec.Code, rec.Body.String())
	}
	recyclePath := filepath.Join(graph, "logseq", ".recycle", "pages_new.md")
	if data, err := os.ReadFile(recyclePath); err != nil || string(data) != "hello 世界" {
		t.Fatalf("expected recycle file, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(graph, "pages", "new.md")); !os.IsNotExist(err) {
		t.Fatalf("source should be removed")
	}
}

func TestFilesETagAndSensitiveDenied(t *testing.T) {
	s, _ := newTestServer(t, false)
	req := httptest.NewRequest(http.MethodGet, "/files/assets/pic.png", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "PNGDATA" {
		t.Fatalf("files status=%d body=%q", rec.Code, rec.Body.String())
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	req = httptest.NewRequest(http.MethodGet, "/files/assets/pic.png", nil)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/files/1Password.opvault/secret.md", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
		t.Fatalf("sensitive file should be denied, got %d", rec.Code)
	}
}

func TestVersionAndHealth(t *testing.T) {
	s, graph := newTestServer(t, false)
	if err := os.WriteFile(filepath.Join(graph, "REVISION"), []byte("graph_rev=2026-12-18 07:00:00\nsrc_rev=2026-12-18 06:50:00\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/version", nil))
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["graph_rev"] != "2026-12-18 07:00:00" || resp["src_rev"] != "2026-12-18 06:50:00" || resp["allow_write"] != false {
		t.Fatalf("unexpected version resp: %+v", resp)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("health=%d", rec.Code)
	}
}

func TestStaticServesIndex(t *testing.T) {
	s, _ := newTestServer(t, false)
	for _, u := range []string{"/", "/index.html", "/some/spa/route"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "index") {
			t.Fatalf("static %s -> %d %q", u, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/js/missing.js", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing asset expected 404 got %d", rec.Code)
	}
}

func TestWriteAllowsSensitivePathRejected(t *testing.T) {
	s, _ := newTestServer(t, true)
	body := bytes.NewBufferString(`{"path":"1Password.opvault/hack.md","content":"x"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/fs/write-file", body)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("sensitive path write should fail")
	}
}

func TestReaddirReturnsRecursiveMarkupPaths(t *testing.T) {
	s, _ := newTestServer(t, false)
	req := httptest.NewRequest(http.MethodGet, "/api/fs/readdir?dir=graph", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"pages/hello.md": true, "journals/2026_12_18.md": true, "logseq/config.edn": true}
	got := map[string]bool{}
	for _, p := range resp.Paths {
		got[p] = true
	}
	for p := range want {
		if !got[p] {
			t.Fatalf("missing recursive path %q in %v", p, resp.Paths)
		}
	}
	for _, p := range resp.Paths {
		if strings.Contains(p, "1Password") || strings.HasSuffix(p, "ignored.txt") {
			t.Fatalf("unexpected path %q", p)
		}
	}
}
