package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
		"pages/ignored.txt":           "ignored",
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
		OK    bool   `json:"ok"`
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

func TestStaticCacheControl(t *testing.T) {
	s, _ := newTestServer(t, false)
	if err := os.MkdirAll(filepath.Join(s.staticDir, "js"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.staticDir, "js", "main.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"/", "/index.html", "/some/spa/route", "/js/main.js"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("static %s -> %d", u, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("static %s Cache-Control=%q, want no-cache", u, got)
		}
	}
	for _, u := range []string{"/", "/js/main.js"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, u, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD static %s -> %d", u, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("HEAD static %s Cache-Control=%q, want no-cache", u, got)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("HEAD static %s returned body len=%d", u, rec.Body.Len())
		}
	}
	st, err := os.Stat(filepath.Join(s.staticDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("If-Modified-Since", st.ModTime().UTC().Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional static expected 304 got %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("304 static Cache-Control=%q, want no-cache", got)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("304 static returned body len=%d", rec.Body.Len())
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if got := rec.Header().Get("Cache-Control"); got != "" {
		t.Fatalf("api health Cache-Control changed to %q", got)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/assets/pic.png", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("files asset -> %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=3600" {
		t.Fatalf("files asset Cache-Control=%q, want existing private, max-age=3600", got)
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

func TestIndexStatusAndSnapshot(t *testing.T) {
	s, graph := newTestServer(t, false)
	s.appBuild = "test-build-abc"
	if err := os.WriteFile(filepath.Join(graph, "REVISION"), []byte("graph_rev=2026-12-18 10:24:55\nsrc_rev=2026-12-17 23:55:16\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	idx := filepath.Join(filepath.Dir(graph), "index")
	if err := os.MkdirAll(idx, 0o755); err != nil {
		t.Fatal(err)
	}
	s.indexDir = idx
	content := []byte("serialized-datascript-db")
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	writeMeta := func(graphRev, appBuild, shaStr string, size int64) {
		t.Helper()
		meta := indexMeta{
			GraphRev: graphRev,
			SrcRev:   "2026-12-17 23:55:16",
			AppBuild: appBuild,
			Kind:     "logseq-datascript-transit",
			Size:     size,
			SHA256:   shaStr,
			BuiltAt:  "2026-12-18T12:00:00Z",
		}
		b, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(idx, "meta.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(idx, "00-main.db"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	writeMeta("2026-12-18 10:24:55", "test-build-abc", sha, int64(len(content)))

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/index/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status code=%d", rec.Code)
	}
	var status map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status["available"] != true || status["graph_rev"] != "2026-12-18 10:24:55" ||
		status["app_build"] != "test-build-abc" || status["sha256"] != sha || status["size"] != float64(len(content)) {
		t.Fatalf("unexpected status: %+v", status)
	}

	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/index/snapshot", nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("snapshot code=%d body=%q", rec.Code, rec.Body.String())
	}
	etag := rec.Header().Get("ETag")
	if etag != `"`+sha+`"` || rec.Header().Get("X-Index-Graph-Rev") != "2026-12-18 10:24:55" {
		t.Fatalf("unexpected headers: etag=%q rev=%q", etag, rec.Header().Get("X-Index-Graph-Rev"))
	}
	req := httptest.NewRequest(http.MethodGet, "/api/index/snapshot", nil)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/index/snapshot", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("post snapshot expected 405 got %d", rec.Code)
	}

	// graph_rev mismatch -> unavailable + 404
	writeMeta("2026-12-18 09:00:00", "test-build-abc", sha, int64(len(content)))
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/index/status", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status["available"] != false || status["reason"] != "graph_rev_mismatch" {
		t.Fatalf("expected graph_rev_mismatch: %+v", status)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/index/snapshot", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("mismatched snapshot expected 404 got %d", rec.Code)
	}

	// app_build mismatch -> unavailable
	writeMeta("2026-12-18 10:24:55", "other-build", sha, int64(len(content)))
	status = map[string]any{}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/index/status", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status["available"] != false || status["reason"] != "app_build_mismatch" {
		t.Fatalf("expected app_build_mismatch: %+v", status)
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

func writeTestGraphFile(t *testing.T, graph, rel, content string) {
	t.Helper()
	p := filepath.Join(graph, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func searchPaths(t *testing.T, s *server, query string) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/fs/search-files?"+query, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("query %q status=%d body=%s", query, rec.Code, rec.Body.String())
	}
	var resp struct {
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Paths
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSearchFilesRankingContentOnlyAndDefaultCompatibility(t *testing.T) {
	s, graph := newTestServer(t, false)
	writeTestGraphFile(t, graph, "pages/aaa-gemini-double.md", "uses gemini in body")
	writeTestGraphFile(t, graph, "pages/gemini-path-only.md", "no keyword here")
	writeTestGraphFile(t, graph, "pages/content-only.md", "mentions Gemini inside")
	writeTestGraphFile(t, graph, "pages/unrelated.md", "nothing")

	if got := searchPaths(t, s, "q=gemini"); !equalStrings(got, []string{
		"pages/aaa-gemini-double.md", "pages/gemini-path-only.md", "pages/content-only.md",
	}) {
		t.Fatalf("default ranking changed: %#v", got)
	}
	// score=3 (path+content) must rank before score=1 (content only);
	// content_only filters the score=2 path-only hit without changing ordering.
	if got := searchPaths(t, s, "q=gemini&content_only=1"); !equalStrings(got, []string{
		"pages/aaa-gemini-double.md", "pages/content-only.md",
	}) {
		t.Fatalf("content_only ranking/filtering mismatch: %#v", got)
	}
	if got := searchPaths(t, s, "q=GEMINI"); !equalStrings(got, []string{
		"pages/aaa-gemini-double.md", "pages/gemini-path-only.md", "pages/content-only.md",
	}) {
		t.Fatalf("case-insensitive search mismatch: %#v", got)
	}
	writeTestGraphFile(t, graph, "pages/中文笔记.md", "包含 关键词 内容")
	if got := searchPaths(t, s, "q=%E4%B8%AD%E6%96%87"); !equalStrings(got, []string{"pages/中文笔记.md"}) {
		t.Fatalf("chinese path search mismatch: %#v", got)
	}
	if got := searchPaths(t, s, "q=%E5%85%B3%E9%94%AE%E8%AF%8D"); !equalStrings(got, []string{"pages/中文笔记.md"}) {
		t.Fatalf("chinese content search mismatch: %#v", got)
	}
	if got := searchPaths(t, s, "q="); len(got) != 0 {
		t.Fatalf("empty q should return no paths: %#v", got)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/fs/search-files?q=gemini", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST search-files expected 405 got %d", rec.Code)
	}
}

func TestSearchFilesContentOnlyNotStarvedByTitleHits(t *testing.T) {
	s, graph := newTestServer(t, false)
	for i := 0; i < 25; i++ {
		writeTestGraphFile(t, graph, fmt.Sprintf("pages/gemini-title-%02d.md", i), "title only body")
	}
	writeTestGraphFile(t, graph, "pages/body-hit.md", "this body mentions gemini")

	defaultPaths := searchPaths(t, s, "q=gemini")
	if len(defaultPaths) != 20 {
		t.Fatalf("default search should keep 20-limit compatibility, got %d", len(defaultPaths))
	}
	for _, p := range defaultPaths {
		if p == "pages/body-hit.md" {
			t.Fatalf("expected default 20 path-hit cut to exclude content hit, got %#v", defaultPaths)
		}
	}
	contentPaths := searchPaths(t, s, "q=gemini&content_only=1")
	if !equalStrings(contentPaths, []string{"pages/body-hit.md"}) {
		t.Fatalf("content_only must return content hit despite >=20 title hits: %#v", contentPaths)
	}
}

func TestSearchFilesLimitCapAndFallback(t *testing.T) {
	s, graph := newTestServer(t, false)
	for i := 0; i < 60; i++ {
		writeTestGraphFile(t, graph, fmt.Sprintf("pages/needle-%02d.md", i), "body")
	}
	if got := searchPaths(t, s, "q=needle"); len(got) != 20 {
		t.Fatalf("default limit expected 20 got %d", len(got))
	}
	if got := searchPaths(t, s, "q=needle&limit=5"); len(got) != 5 {
		t.Fatalf("limit=5 expected 5 got %d", len(got))
	}
	if got := searchPaths(t, s, "q=needle&limit=999"); len(got) != 50 {
		t.Fatalf("limit=999 must be capped at 50 got %d", len(got))
	}
	for _, raw := range []string{"abc", "0", "-1"} {
		if got := searchPaths(t, s, "q=needle&limit="+raw); len(got) != 20 {
			t.Fatalf("invalid limit=%s should fall back to 20 got %d", raw, len(got))
		}
	}
}
