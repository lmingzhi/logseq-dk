package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxBodyBytes = 32 << 20

const (
	searchCacheTTL      = 30 * time.Second
	searchCacheMaxItems = 8
)

type server struct {
	staticDir      string
	graphRoot      string
	graphName      string
	allowWrite     bool
	indexDir       string
	stateDir       string
	appBuild       string
	searchMu       sync.Mutex
	searchCache    map[string]searchCacheEntry
	searchCacheSeq uint64
}

type searchHit struct {
	path       string
	score      int
	contentHit bool
}

type searchCacheEntry struct {
	ts   time.Time
	seq  uint64
	hits []searchHit
}

type indexMeta struct {
	GraphRev string `json:"graph_rev"`
	SrcRev   string `json:"src_rev"`
	AppBuild string `json:"app_build"`
	Kind     string `json:"kind"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	BuiltAt  string `json:"built_at"`
}

type fileEntry struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Size    int64  `json:"size"`
	Mtime   int64  `json:"mtime"`
	Type    string `json:"type"`
}

var allowedExt = map[string]bool{
	".md":         true,
	".markdown":   true,
	".org":        true,
	".excalidraw": true,
	".edn":        true,
	".css":        true,
}

var deniedNames = map[string]bool{
	".claude":            true,
	"1Password.opvault":  true,
	".note_index.sqlite": true,
	".DS_Store":          true,
}

func (s *server) resolvePath(rel string, allowSensitive bool) (string, error) {
	rel = strings.TrimSpace(rel)
	rel = strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(rel, "/") {
		return "", errors.New("absolute path is not allowed")
	}
	// accept paths that accidentally carry the graph dir prefix
	if strings.HasPrefix(rel, s.graphName+"/") {
		rel = strings.TrimPrefix(rel, s.graphName+"/")
	}
	if rel == "" || rel == "." {
		return "", errors.New("empty path")
	}
	if strings.ContainsRune(rel, 0) {
		return "", errors.New("invalid path")
	}
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("path escapes graph root")
	}
	_ = allowSensitive
	if err := checkDenied(clean); err != nil {
		return "", err
	}
	target := filepath.Join(s.graphRoot, filepath.FromSlash(clean))
	relToRoot, err := filepath.Rel(s.graphRoot, target)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(os.PathSeparator)) {
		return "", errors.New("path escapes graph root")
	}
	// Symlink check: evaluate existing target or existing parent
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		if !withinRoot(s.graphRoot, resolved) {
			return "", errors.New("symlink escapes graph root")
		}
	} else if os.IsNotExist(err) {
		parent := filepath.Dir(target)
		for {
			if resolved, err2 := filepath.EvalSymlinks(parent); err2 == nil {
				if !withinRoot(s.graphRoot, resolved) {
					return "", errors.New("symlink escapes graph root")
				}
				break
			}
			next := filepath.Dir(parent)
			if next == parent {
				break
			}
			parent = next
		}
	}
	return target, nil
}

func withinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func checkDenied(rel string) error {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, part := range parts {
		if deniedNames[part] {
			return errors.New("path is not allowed")
		}
		if strings.HasPrefix(part, ".") && part != "." && part != ".." {
			// hidden paths, including .git/.claude/.recycle and logseq/.recycle
			return errors.New("hidden path is not allowed")
		}
		if part == "bak" && i > 0 && parts[i-1] == "logseq" {
			return errors.New("logseq backup path is not allowed")
		}
		if part == "version-files" && i > 0 && parts[i-1] == "logseq" {
			return errors.New("logseq version files are not allowed")
		}
	}
	return nil
}

func skipDir(rel string, name string) bool {
	if name == "assets" || name == "node_modules" {
		// assets are served on demand via /files, not in the initial listing
		return true
	}
	if strings.HasPrefix(name, ".") {
		return true
	}
	if deniedNames[name] {
		return true
	}
	slash := filepath.ToSlash(rel)
	if slash == "logseq/bak" || slash == "logseq/version-files" || slash == "logseq/.recycle" {
		return true
	}
	return false
}

func (s *server) walkFiles() ([]fileEntry, error) {
	entries := make([]fileEntry, 0, 4096)
	err := filepath.WalkDir(s.graphRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, relErr := filepath.Rel(s.graphRoot, p)
		if relErr != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if skipDir(rel, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if err := checkDenied(rel); err != nil {
			return nil
		}
		if !allowedExt[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		entries = append(entries, fileEntry{
			Path:    rel,
			Name:    d.Name(),
			Content: string(data),
			Size:    info.Size(),
			Mtime:   info.ModTime().UnixMilli(),
			Type:    "file",
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func (s *server) requireWrite(w http.ResponseWriter) bool {
	if !s.allowWrite {
		writeErr(w, http.StatusForbidden, "read-only mode: writes are disabled")
		return false
	}
	return true
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxBodyBytes {
		return errors.New("request body too large")
	}
	return json.Unmarshal(body, dst)
}

func (s *server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"graph":       s.graphName,
		"allow_write": s.allowWrite,
	})
}

func (s *server) readRevision() (graphRev string, srcRev string) {
	if data, err := os.ReadFile(filepath.Join(s.graphRoot, "REVISION")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			parts := strings.SplitN(strings.TrimSpace(line), "=", 2)
			if len(parts) != 2 {
				continue
			}
			switch parts[0] {
			case "graph_rev":
				graphRev = parts[1]
			case "src_rev":
				srcRev = parts[1]
			}
		}
	}
	return
}

func detectAppBuild(staticDir string) string {
	if v := strings.TrimSpace(os.Getenv("APP_BUILD")); v != "" {
		return v
	}
	commit := "unknown"
	for _, p := range []string{"/app/SRC_COMMIT", filepath.Join(filepath.Dir(staticDir), "SRC_COMMIT")} {
		if data, err := os.ReadFile(p); err == nil {
			if v := strings.TrimSpace(string(data)); v != "" {
				commit = v
				break
			}
		}
	}
	f, err := os.Open(filepath.Join(staticDir, "js", "main.js"))
	if err != nil {
		return commit + "-dev"
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return commit + "-dev"
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if len(sum) > 12 {
		sum = sum[:12]
	}
	return commit + "-" + sum
}

func (s *server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	graphRev, srcRev := s.readRevision()
	resp := map[string]any{
		"graph":       s.graphName,
		"allow_write": s.allowWrite,
		"graph_rev":   graphRev,
		"src_rev":     srcRev,
		"app_build":   s.appBuild,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) loadIndexMeta() (*indexMeta, string) {
	if s.indexDir == "" {
		return nil, "index_dir_not_configured"
	}
	data, err := os.ReadFile(filepath.Join(s.indexDir, "meta.json"))
	if err != nil {
		return nil, "meta_missing"
	}
	var meta indexMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, "meta_invalid"
	}
	graphRev, _ := s.readRevision()
	if graphRev == "" || meta.GraphRev != graphRev {
		return nil, "graph_rev_mismatch"
	}
	if meta.AppBuild == "" || meta.AppBuild != s.appBuild {
		return nil, "app_build_mismatch"
	}
	st, err := os.Stat(filepath.Join(s.indexDir, "00-main.db"))
	if err != nil || st.IsDir() {
		return nil, "snapshot_missing"
	}
	if meta.Size <= 0 || st.Size() != meta.Size {
		return nil, "size_mismatch"
	}
	if meta.SHA256 == "" {
		return nil, "sha256_missing"
	}
	return &meta, ""
}

func (s *server) handleIndexStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	graphRev, srcRev := s.readRevision()
	resp := map[string]any{
		"available": false,
		"graph_rev": graphRev,
		"src_rev":   srcRev,
		"app_build": s.appBuild,
	}
	meta, reason := s.loadIndexMeta()
	if meta == nil {
		resp["reason"] = reason
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp["available"] = true
	resp["graph_rev"] = meta.GraphRev
	resp["src_rev"] = meta.SrcRev
	resp["app_build"] = meta.AppBuild
	resp["kind"] = meta.Kind
	resp["size"] = meta.Size
	resp["sha256"] = meta.SHA256
	resp["built_at"] = meta.BuiltAt
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) handleIndexSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	meta, reason := s.loadIndexMeta()
	if meta == nil {
		writeErr(w, http.StatusNotFound, reason)
		return
	}
	target := filepath.Join(s.indexDir, "00-main.db")
	f, err := os.Open(target)
	if err != nil {
		writeErr(w, http.StatusNotFound, "snapshot unavailable")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "stat failed")
		return
	}
	etag := `"` + meta.SHA256 + `"`
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("X-Index-SHA256", meta.SHA256)
	w.Header().Set("X-Index-Graph-Rev", meta.GraphRev)
	w.Header().Set("X-Index-App-Build", meta.AppBuild)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	http.ServeContent(w, r, "00-main.db", st.ModTime(), f)
}

func parseSearchLimit(raw string) int {
	const defaultLimit = 20
	const maxLimit = 50
	if raw == "" {
		return defaultLimit
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return defaultLimit
	}
	if n > maxLimit {
		return maxLimit
	}
	return n
}

func parseSearchOffset(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func (s *server) cachedSearchHits(q string) ([]searchHit, bool) {
	s.searchMu.Lock()
	defer s.searchMu.Unlock()
	if s.searchCache == nil {
		return nil, false
	}
	entry, ok := s.searchCache[q]
	if !ok {
		return nil, false
	}
	if time.Since(entry.ts) > searchCacheTTL {
		delete(s.searchCache, q)
		return nil, false
	}
	return entry.hits, true
}

func (s *server) rememberSearchHits(q string, hits []searchHit) {
	s.searchMu.Lock()
	defer s.searchMu.Unlock()
	if s.searchCache == nil {
		s.searchCache = make(map[string]searchCacheEntry)
	}
	now := time.Now()
	for k, e := range s.searchCache {
		if now.Sub(e.ts) > searchCacheTTL {
			delete(s.searchCache, k)
		}
	}
	if _, exists := s.searchCache[q]; !exists && len(s.searchCache) >= searchCacheMaxItems {
		oldestKey := ""
		var oldestSeq uint64
		for k, e := range s.searchCache {
			if oldestKey == "" || e.seq < oldestSeq {
				oldestKey, oldestSeq = k, e.seq
			}
		}
		if oldestKey != "" {
			delete(s.searchCache, oldestKey)
		}
	}
	s.searchCacheSeq++
	s.searchCache[q] = searchCacheEntry{ts: now, seq: s.searchCacheSeq, hits: hits}
}

func (s *server) searchHitsForQuery(q string) ([]searchHit, error) {
	if hits, ok := s.cachedSearchHits(q); ok {
		return hits, nil
	}
	entries, err := s.walkFiles()
	if err != nil {
		return nil, err
	}
	hits := make([]searchHit, 0, 32)
	for _, e := range entries {
		pathHit := strings.Contains(strings.ToLower(e.Path), q)
		contentHit := strings.Contains(strings.ToLower(e.Content), q)
		score := 0
		if pathHit {
			score += 2
		}
		if contentHit {
			score++
		}
		if score > 0 {
			hits = append(hits, searchHit{path: e.Path, score: score, contentHit: contentHit})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].path < hits[j].path
	})
	s.rememberSearchHits(q, hits)
	return hits, nil
}

func (s *server) handleSearchFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query := r.URL.Query()
	q := strings.ToLower(strings.TrimSpace(query.Get("q")))
	limit := parseSearchLimit(query.Get("limit"))
	offset := parseSearchOffset(query.Get("offset"))
	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"paths":    []string{},
			"total":    0,
			"offset":   0,
			"limit":    limit,
			"has_more": false,
		})
		return
	}
	contentOnly := query.Get("content_only") == "1"
	allHits, err := s.searchHitsForQuery(q)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to list graph")
		return
	}
	hits := allHits
	if contentOnly {
		filtered := make([]searchHit, 0, len(allHits))
		for _, h := range allHits {
			if h.contentHit {
				filtered = append(filtered, h)
			}
		}
		hits = filtered
	}
	total := len(hits)
	paths := make([]string, 0, limit)
	if offset < total {
		end := offset + limit
		if end > total {
			end = total
		}
		for _, h := range hits[offset:end] {
			paths = append(paths, h.path)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"paths":    paths,
		"total":    total,
		"offset":   offset,
		"limit":    limit,
		"has_more": offset+len(paths) < total,
	})
}

const maxUserStateBytes = 64 << 10

type userState struct {
	Favorites      []string `json:"favorites"`
	RecentPages    []string `json:"recent_pages"`
	RecentSearches []string `json:"recent_searches"`
}

func (s *server) userStatePath() string {
	return filepath.Join(s.stateDir, "user-state.json")
}

func normalizeUserState(st userState) userState {
	if st.Favorites == nil {
		st.Favorites = []string{}
	}
	if st.RecentPages == nil {
		st.RecentPages = []string{}
	}
	if st.RecentSearches == nil {
		st.RecentSearches = []string{}
	}
	return st
}

func (s *server) handleUserState(w http.ResponseWriter, r *http.Request) {
	if s.stateDir == "" {
		writeErr(w, http.StatusNotFound, "user state disabled")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		data, err := os.ReadFile(s.userStatePath())
		if err != nil {
			if os.IsNotExist(err) {
				writeJSON(w, http.StatusOK, normalizeUserState(userState{}))
				return
			}
			writeErr(w, http.StatusInternalServerError, "read user state failed")
			return
		}
		var st userState
		if err := json.Unmarshal(data, &st); err != nil {
			writeJSON(w, http.StatusOK, normalizeUserState(userState{}))
			return
		}
		writeJSON(w, http.StatusOK, normalizeUserState(st))
	case http.MethodPost:
		defer r.Body.Close()
		body, err := io.ReadAll(io.LimitReader(r.Body, maxUserStateBytes+1))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "read body failed")
			return
		}
		if len(body) > maxUserStateBytes {
			writeErr(w, http.StatusRequestEntityTooLarge, "user state too large")
			return
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
			writeErr(w, http.StatusBadRequest, "invalid json")
			return
		}
		for k := range raw {
			if k != "favorites" && k != "recent_pages" && k != "recent_searches" {
				writeErr(w, http.StatusBadRequest, "unknown field: "+k)
				return
			}
		}
		var st userState
		if err := json.Unmarshal(body, &st); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid user state")
			return
		}
		st = normalizeUserState(st)
		canonical, err := json.Marshal(st)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "encode user state failed")
			return
		}
		if err := s.atomicWrite(s.userStatePath(), canonical); err != nil {
			writeErr(w, http.StatusInternalServerError, "write user state failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *server) handleBacklinks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	name := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("name")))
	if name == "" {
		writeJSON(w, http.StatusOK, map[string]any{"paths": []string{}})
		return
	}
	entries, err := s.walkFiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to list graph")
		return
	}
	needle := "[[" + name + "]]"
	tagRef := "#" + name
	paths := make([]string, 0, 16)
	for _, e := range entries {
		lower := strings.ToLower(e.Content)
		hit := strings.Contains(lower, needle)
		if !hit && strings.Contains(lower, tagRef) {
			for from := 0; ; {
				i := strings.Index(lower[from:], tagRef)
				if i < 0 {
					break
				}
				end := from + i + len(tagRef)
				nextBoundary := end >= len(lower)
				if !nextBoundary {
					c := lower[end]
					nextBoundary = !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '/')
				}
				if nextBoundary {
					hit = true
					break
				}
				from = end
			}
		}
		if hit {
			paths = append(paths, e.Path)
			if len(paths) >= 20 {
				break
			}
		}
	}
	sort.Strings(paths)
	writeJSON(w, http.StatusOK, map[string]any{"paths": paths})
}

var (
	pageRefRe = regexp.MustCompile(`\[\[([^\]\|#]+)`)
	tagRefRe  = regexp.MustCompile(`#([A-Za-z0-9_\-\p{Han}/]+)`)
)

func (s *server) handleGraph(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	entries, err := s.walkFiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to list graph")
		return
	}
	type gpage struct {
		Name     string `json:"name"`
		Original string `json:"original"`
		Journal  bool   `json:"journal"`
	}
	pages := make([]gpage, 0, 4096)
	nameByLower := make(map[string]string, 4096)
	pageByLower := make(map[string]gpage, 4096)
	stems := make(map[string]string, 4096)
	contentByPath := make(map[string]string, 4096)
	for _, e := range entries {
		p := e.Path
		var stem, prefix string
		isJournal := false
		switch {
		case strings.HasPrefix(p, "pages/"):
			stem, prefix = strings.TrimSuffix(strings.TrimPrefix(p, "pages/"), path.Ext(p)), "pages/"
		case strings.HasPrefix(p, "journals/"):
			stem, prefix, isJournal = strings.TrimSuffix(strings.TrimPrefix(p, "journals/"), path.Ext(p)), "journals/", true
		default:
			continue
		}
		if stem == "" || prefix == "" {
			continue
		}
		lower := strings.ToLower(stem)
		if _, ok := pageByLower[lower]; ok {
			continue
		}
		gp := gpage{Name: lower, Original: stem, Journal: isJournal}
		pageByLower[lower] = gp
		pages = append(pages, gp)
		nameByLower[lower] = stem
		stems[p] = lower
		contentByPath[p] = e.Content
	}
	linkSet := make(map[[2]string]struct{})
	tagSet := make(map[string]string)
	for _, e := range entries {
		srcLower, ok := stems[e.Path]
		if !ok {
			continue
		}
		src := nameByLower[srcLower]
		for _, m := range pageRefRe.FindAllStringSubmatch(e.Content, -1) {
			target := strings.ToLower(strings.TrimSpace(m[1]))
			if orig, ok := nameByLower[target]; ok && orig != src {
				linkSet[[2]string{src, orig}] = struct{}{}
			}
		}
		for _, m := range tagRefRe.FindAllStringSubmatch(e.Content, -1) {
			target := strings.ToLower(strings.TrimSpace(m[1]))
			if orig, ok := nameByLower[target]; ok && orig != src {
				linkSet[[2]string{src, orig}] = struct{}{}
				tagSet[target] = orig
			}
		}
	}
	_ = contentByPath
	links := make([][2]string, 0, len(linkSet))
	for l := range linkSet {
		links = append(links, l)
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i][0] != links[j][0] {
			return links[i][0] < links[j][0]
		}
		return links[i][1] < links[j][1]
	})
	sort.Slice(pages, func(i, j int) bool { return pages[i].Name < pages[j].Name })
	tags := make([]string, 0, len(tagSet))
	for _, orig := range tagSet {
		tags = append(tags, orig)
	}
	sort.Strings(tags)
	writeJSON(w, http.StatusOK, map[string]any{
		"pages": pages,
		"links": links,
		"tags":  tags,
	})
}

func (s *server) handleOpenDir(w http.ResponseWriter, r *http.Request) {
	entries, err := s.walkFiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to list graph")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":  s.graphName,
		"files": entries,
	})
}

func (s *server) handleReadFile(w http.ResponseWriter, r *http.Request) {
	target, err := s.resolvePath(r.URL.Query().Get("path"), false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	data, err := os.ReadFile(target)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, http.StatusNotFound, "file not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "read failed")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *server) handleStat(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	var target string
	var err error
	if rel == "graph" || rel == s.graphName || rel == "" {
		target = s.graphRoot
	} else {
		target, err = s.resolvePath(rel, false)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := os.Stat(target)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	typ := "file"
	if info.IsDir() {
		typ = "directory"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":  strings.TrimLeft(filepath.ToSlash(rel), "/"),
		"type":  typ,
		"size":  info.Size(),
		"mtime": info.ModTime().UnixMilli(),
	})
}

func (s *server) listMarkupPaths() ([]string, error) {
	paths := make([]string, 0, 4096)
	err := filepath.WalkDir(s.graphRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, relErr := filepath.Rel(s.graphRoot, p)
		if relErr != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if skipDir(rel, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if checkDenied(rel) != nil {
			return nil
		}
		if !allowedExt[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		paths = append(paths, rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	return paths, nil
}

func (s *server) handleReaddir(w http.ResponseWriter, r *http.Request) {
	paths, err := s.listMarkupPaths()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "readdir failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"paths": paths})
}

func (s *server) handleWriteFile(w http.ResponseWriter, r *http.Request) {
	if l := s.logWriteGuard(w, r); !l {
		return
	}
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	target, err := s.resolvePath(req.Path, true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.atomicWrite(target, []byte(req.Content)); err != nil {
		writeErr(w, http.StatusInternalServerError, "write failed")
		return
	}
	info, err := os.Stat(target)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "stat failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"path":  strings.TrimLeft(filepath.ToSlash(req.Path), "/"),
		"mtime": info.ModTime().UnixMilli(),
		"size":  info.Size(),
	})
}

// logWriteGuard checks allow-write flag; returns false when request was rejected.
func (s *server) logWriteGuard(w http.ResponseWriter, r *http.Request) bool {
	if !s.requireWrite(w) {
		return false
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	return true
}

func (s *server) atomicWrite(target string, data []byte) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ls-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		cleanup()
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (s *server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	if !s.logWriteGuard(w, r) {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	target, err := s.resolvePath(req.Path, true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "mkdir failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleUnlink(w http.ResponseWriter, r *http.Request) {
	if !s.logWriteGuard(w, r) {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	target, err := s.resolvePath(req.Path, true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := os.Stat(target)
	if err != nil {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	if info.IsDir() {
		writeErr(w, http.StatusBadRequest, "cannot unlink a directory")
		return
	}
	rel, err := filepath.Rel(s.graphRoot, target)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid path")
		return
	}
	recycleDir := filepath.Join(s.graphRoot, "logseq", ".recycle")
	if err := os.MkdirAll(recycleDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "recycle dir failed")
		return
	}
	flattened := strings.ReplaceAll(filepath.ToSlash(rel), "/", "_")
	dest := filepath.Join(recycleDir, flattened)
	data, err := os.ReadFile(target)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "read failed")
		return
	}
	if err := s.atomicWrite(dest, data); err != nil {
		writeErr(w, http.StatusInternalServerError, "recycle write failed")
		return
	}
	if err := os.Remove(target); err != nil {
		writeErr(w, http.StatusInternalServerError, "unlink failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recycled": flattened})
}

func (s *server) handleRenameCopy(w http.ResponseWriter, r *http.Request, isCopy bool) {
	if !s.logWriteGuard(w, r) {
		return
	}
	var req struct {
		OldPath string `json:"oldPath"`
		NewPath string `json:"newPath"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	oldTarget, err := s.resolvePath(req.OldPath, true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	newTarget, err := s.resolvePath(req.NewPath, true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if isCopy {
		data, err := os.ReadFile(oldTarget)
		if err != nil {
			writeErr(w, http.StatusNotFound, "source not found")
			return
		}
		if err := s.atomicWrite(newTarget, data); err != nil {
			writeErr(w, http.StatusInternalServerError, "copy failed")
			return
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(newTarget), 0o755); err != nil {
			writeErr(w, http.StatusInternalServerError, "mkdir failed")
			return
		}
		if err := os.Rename(oldTarget, newTarget); err != nil {
			writeErr(w, http.StatusInternalServerError, "rename failed")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/files/")
	target, err := s.resolvePath(rel, false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	ext := strings.ToLower(filepath.Ext(target))
	if ct := mime.TypeByExtension(ext); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	etag := fmt.Sprintf(`"%x-%x"`, info.Size(), info.ModTime().UnixNano())
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	f, err := os.Open(target)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open failed")
		return
	}
	defer f.Close()
	http.ServeContent(w, r, filepath.Base(target), info.ModTime(), f)
}

func (s *server) serveStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	clean := path.Clean("/" + r.URL.Path)
	isIndex := clean == "/" || clean == "/index.html"
	if clean == "/" {
		clean = "/index.html"
	}
	fp := filepath.Join(s.staticDir, filepath.FromSlash(strings.TrimLeft(clean, "/")))
	if isIndex {
		fp = filepath.Join(s.staticDir, "index.html")
	} else if st, err := os.Stat(fp); err != nil || st.IsDir() {
		if path.Ext(clean) != "" && path.Ext(clean) != ".html" {
			http.NotFound(w, r)
			return
		}
		fp = filepath.Join(s.staticDir, "index.html")
	}
	f, err := os.Open(fp)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if ct := mime.TypeByExtension(filepath.Ext(fp)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, filepath.Base(fp), st.ModTime(), f)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/health":
		s.handleHealth(w, r)
	case r.URL.Path == "/api/version":
		s.handleVersion(w, r)
	case r.URL.Path == "/api/index/status":
		s.handleIndexStatus(w, r)
	case r.URL.Path == "/api/index/snapshot":
		s.handleIndexSnapshot(w, r)
	case r.URL.Path == "/api/fs/open-dir":
		s.handleOpenDir(w, r)
	case r.URL.Path == "/api/fs/search-files":
		s.handleSearchFiles(w, r)
	case r.URL.Path == "/api/user-state":
		s.handleUserState(w, r)
	case r.URL.Path == "/api/fs/backlinks":
		s.handleBacklinks(w, r)
	case r.URL.Path == "/api/fs/graph":
		s.handleGraph(w, r)
	case r.URL.Path == "/api/fs/read-file":
		s.handleReadFile(w, r)
	case r.URL.Path == "/api/fs/stat":
		s.handleStat(w, r)
	case r.URL.Path == "/api/fs/readdir":
		s.handleReaddir(w, r)
	case r.URL.Path == "/api/fs/write-file":
		s.handleWriteFile(w, r)
	case r.URL.Path == "/api/fs/mkdir":
		s.handleMkdir(w, r)
	case r.URL.Path == "/api/fs/unlink":
		s.handleUnlink(w, r)
	case r.URL.Path == "/api/fs/rename":
		s.handleRenameCopy(w, r, false)
	case r.URL.Path == "/api/fs/copy":
		s.handleRenameCopy(w, r, true)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		writeErr(w, http.StatusNotFound, "unknown api")
	case strings.HasPrefix(r.URL.Path, "/files/"):
		s.handleFiles(w, r)
	default:
		s.serveStatic(w, r)
	}
}

func healthCheck(url string) int {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "health check failed:", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "health check status:", resp.StatusCode)
		return 1
	}
	return 0
}

func main() {
	var (
		listen     = flag.String("listen", "0.0.0.0:3001", "listen address")
		staticDir  = flag.String("static", "/app/static", "static files directory")
		graphDir   = flag.String("graph", "/graphroot/00-main", "graph data directory")
		indexDir   = flag.String("index-dir", "", "optional prebuilt index directory")
		stateDir   = flag.String("state-dir", "", "optional user state directory (outside graph)")
		allowWrite = flag.Bool("allow-write", false, "allow write endpoints")
		healthURL  = flag.String("health-check", "", "perform HTTP health check against URL and exit")
	)
	flag.Parse()

	if *healthURL != "" {
		os.Exit(healthCheck(*healthURL))
	}

	absGraph, err := filepath.Abs(*graphDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid graph dir:", err)
		os.Exit(2)
	}
	if st, err := os.Stat(absGraph); err != nil || !st.IsDir() {
		fmt.Fprintln(os.Stderr, "graph dir not readable:", absGraph)
		os.Exit(2)
	}
	absStatic, err := filepath.Abs(*staticDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid static dir:", err)
		os.Exit(2)
	}
	absIndex := ""
	if strings.TrimSpace(*indexDir) != "" {
		absIndex, err = filepath.Abs(*indexDir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid index dir:", err)
			os.Exit(2)
		}
	}
	absState := ""
	if strings.TrimSpace(*stateDir) != "" {
		absState, err = filepath.Abs(*stateDir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid state dir:", err)
			os.Exit(2)
		}
	}
	s := &server{
		staticDir:  absStatic,
		graphRoot:  absGraph,
		graphName:  filepath.Base(absGraph),
		allowWrite: *allowWrite,
		indexDir:   absIndex,
		stateDir:   absState,
		appBuild:   detectAppBuild(absStatic),
	}
	fmt.Fprintf(os.Stderr, "logseq-bridge listen=%s static=%s graph=%s index_dir=%s state_dir=%s app_build=%s allow_write=%v\n",
		*listen, s.staticDir, s.graphRoot, s.indexDir, s.stateDir, s.appBuild, s.allowWrite)
	if err := http.ListenAndServe(*listen, s); err != nil {
		fmt.Fprintln(os.Stderr, "server error:", err)
		os.Exit(1)
	}
}
