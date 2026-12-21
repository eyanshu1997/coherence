package server

import (
	"bytes"
	"coherence/internal/auth"
	"coherence/internal/config"
	"coherence/internal/docgen"
	"coherence/internal/versioning"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const sessionTTL = 86400 * 15 // 15 days

// matches /assets/foo.js?vNN or /assets/foo.css?vNN — used to rewrite stale versions in served HTML
var assetVerRe = regexp.MustCompile(`(/assets/[^"?]+\?)v\d+`)

const maxUploadBytes = 50 * 1024 * 1024
const maxImageBytes = 10 * 1024 * 1024

var allowedImageTypes = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/gif":  ".gif",
	"image/webp": ".webp",
}

// Handler holds shared server state.
type Handler struct {
	cfg   *config.Config
	dgCfg *docgen.Config
	mux   *http.ServeMux
	ver   *versioning.Store

	reindexMu      sync.Mutex
	reindexPending bool

	verifierOnce sync.Once
	verifier     *auth.ALBVerifier
	jwtLogMu     sync.Mutex
	jwtLoggedAt  time.Time
}

func New(cfg *config.Config, dgCfg *docgen.Config) *Handler {
	h := &Handler{cfg: cfg, dgCfg: dgCfg, mux: http.NewServeMux()}
	h.mux.HandleFunc("/", h.dispatch)
	return h
}

// reindex rebuilds the folder indexes, coalescing concurrent requests.
//
// Each mutating handler used to spawn its own "go ReindexAll", and that is a
// full walk of the tree which re-reads every document to extract its title and
// rewrites every index.html. Overlapping walks raced on the same writes, and
// nothing bounded how many could be in flight. One at a time, with a single
// follow-up run if work arrived while one was going, gives the same result.
func (h *Handler) reindex() {
	h.reindexMu.Lock()
	if h.reindexPending {
		h.reindexMu.Unlock()
		return // a run is already queued; it will pick up this change too
	}
	h.reindexPending = true
	h.reindexMu.Unlock()

	go func() {
		for {
			docgen.ReindexAll(h.dgCfg)
			h.reindexMu.Lock()
			h.reindexPending = false
			h.reindexMu.Unlock()
			return
		}
	}()
}

// SetVersionStore attaches a snapshot store. A nil store leaves versioning off;
// every call on *versioning.Store is nil-safe, so handlers need no guards.
func (h *Handler) SetVersionStore(v *versioning.Store) { h.ver = v }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) dispatch(w http.ResponseWriter, r *http.Request) {
	// Strip nginx proxy prefix
	p := r.URL.Path
	if strings.HasPrefix(p, "/comment-api") {
		p = p[len("/comment-api"):]
	}

	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.WriteHeader(200)
		return
	}

	user := h.currentUser(r)
	log.Printf("Access user = %s %s %s", user, r.Method, p)

	switch r.Method {
	case http.MethodGet:
		switch p {
		case "/comments":
			h.handleGetComments(w, r)
		case "/list-folders":
			h.handleListFolders(w, r)
		case "/search":
			h.handleSearch(w, r)
		case "/auth/check":
			h.handleAuthCheck(w, r)
		case "/auth/login":
			h.handleLoginPage(w, r)
		case "/auth/logout":
			h.handleLogout(w, r)
		case "/auth/share/check":
			h.handleShareCheck(w, r)
		case "/doc-history":
			h.handleDocHistory(w, r)
		case "/doc-version":
			h.handleDocVersion(w, r)
		case "/doc-diff":
			h.handleDocDiff(w, r)
		default:
			if strings.HasPrefix(p, "/assets/") {
				h.serveAsset(w, r, p[len("/assets/"):])
			} else {
				h.serveStatic(w, r, p)
			}
		}
	case http.MethodPost:
		switch p {
		case "/comment":
			h.handlePostComment(w, r)
		case "/acknowledge":
			h.handleAcknowledgeComment(w, r)
		case "/delete-doc":
			h.handleDeleteDoc(w, r)
		case "/delete-folder":
			h.handleDeleteFolder(w, r)
		case "/exclude-session":
			h.handleExcludeSession(w, r)
		case "/delete-session":
			h.handleDeleteSession(w, r)
		case "/auth/login":
			h.handleLoginPost(w, r)
		case "/auth/share/create":
			h.handleShareCreate(w, r)
		case "/reply-comment":
			h.handleReplyComment(w, r)
		case "/add-reply":
			h.handleAddReply(w, r)
		case "/delete-comment":
			h.handleDeleteComment(w, r)
		case "/create-folder":
			h.handleCreateFolder(w, r)
		case "/rename-folder":
			h.handleRenameFolder(w, r)
		case "/move-folder":
			h.handleMoveFolder(w, r)
		case "/rename-doc":
			h.handleRenameDoc(w, r)
		case "/move-doc":
			h.handleMoveDoc(w, r)
		case "/create-doc":
			h.handleCreateDoc(w, r)
		case "/update-doc":
			h.handleUpdateDoc(w, r)
		case "/restore-doc":
			h.handleRestoreDoc(w, r)
		case "/reindex":
			h.handleReindex(w, r)
		case "/upload-file":
			h.handleUploadFile(w, r)
		case "/upload-image":
			h.handleUploadImage(w, r)
		default:
			sendJSON(w, 404, map[string]any{"error": "not found"})
		}
	default:
		w.WriteHeader(405)
	}
}

// ── helpers ────────────────────────────────────────────────────────────────

func sendJSON(w http.ResponseWriter, code int, data any) {
	body, _ := json.Marshal(data)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	w.Write(body)
}

func sendHTML(w http.ResponseWriter, code int, body string) {
	b := []byte(body)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	w.Write(b)
}

func redirect(w http.ResponseWriter, r *http.Request, location string, extraHeaders ...[]string) {
	for _, kv := range extraHeaders {
		w.Header().Add(kv[0], kv[1])
	}
	http.Redirect(w, r, location, http.StatusFound)
}

// maxJSONBody bounds a JSON request body. Document content arrives this way, so
// it has to be generous, but unbounded means one request can exhaust memory.
const maxJSONBody = 32 << 20

func readBody(r *http.Request) (map[string]any, error) {
	body := map[string]any{}
	if r.ContentLength == 0 {
		return body, nil
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxJSONBody)).Decode(&body); err != nil {
		return nil, err
	}
	return body, nil
}

func (h *Handler) loadAuthConfig() *auth.AuthConfig {
	return auth.LoadConfig(h.cfg.AuthFile)
}

func (h *Handler) sessionOK(r *http.Request) bool {
	cfg := h.loadAuthConfig()
	if cfg == nil {
		return true // no auth configured — open
	}
	cookie, err := r.Cookie("docs_session")
	if err != nil {
		return false
	}
	return auth.VerifySessionToken(cookie.Value, cfg.SessionSecret)
}

func (h *Handler) apiKeyOK(r *http.Request) bool {
	if h.cfg.APIKey == "" {
		return false
	}
	presented := r.Header.Get("Authorization")
	expected := "Bearer " + h.cfg.APIKey
	// Constant time: a byte-at-a-time comparison leaks the key's prefix to a
	// caller able to measure response timing.
	return subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1
}

// apiWriteAllowed reports whether the caller is authenticated at all. It is the
// floor for every mutating endpoint; apiOwnerWrite adds authorization on top.
//
// The four deployment shapes, in order:
//
//	API key          → automation (the coherence-doc CLI in remote mode)
//	password auth     → a valid docs_session cookie is required
//	auth proxy        → an identity from the proxy is required (ALB OIDC JWT)
//	nothing at all    → local-only mode, open
//
// The auth-proxy case is why this is not just a session check: with
// ALLOWED_USERS set and no password file, loadAuthConfig returns nil and
// sessionOK is vacuously true, so a session check alone authenticates nobody.
func (h *Handler) apiWriteAllowed(r *http.Request) bool {
	if h.apiKeyOK(r) {
		return true
	}
	if authCfg := h.loadAuthConfig(); authCfg != nil {
		return h.sessionOK(r)
	}
	if len(h.cfg.AllowedUsers) > 0 || h.cfg.AllowedDomain != "" {
		return h.currentUser(r) != "anonymous"
	}
	// No API key, no password file, no allowlist: local-only mode.
	return h.cfg.APIKey == ""
}

// apiOwnerWrite reports whether the caller may mutate the doc tree: create,
// rename, move, delete, upload, restore, or read history.
//
// Being authenticated is not enough. With GUEST_ACCESS=true a reader outside the
// allowlist is served pages in read-only mode, and the UI hides every write
// control from them — this is the server-side half of that contract. History
// reads are gated here too, because snapshots retain documents that were
// deliberately deleted.
func (h *Handler) apiOwnerWrite(r *http.Request) bool {
	if h.apiKeyOK(r) || h.localCLI(r) {
		return true
	}
	if !h.apiWriteAllowed(r) {
		return false
	}
	return h.userAllowed(h.currentUser(r))
}

// localCLI reports whether a request originated on this host rather than being
// forwarded by the auth proxy.
//
// A loopback RemoteAddr alone means nothing: nginx proxies to 127.0.0.1, so
// every internet request arrives from loopback — which is why the checks this
// replaces rejected nobody. A reverse proxy does however always stamp
// X-Forwarded-For / X-Real-IP (and cannot be made not to by the client, since
// proxy_set_header overwrites whatever was sent), so their absence on a loopback
// connection does distinguish a local caller.
//
// Trusting that caller grants nothing new: a process on this host can already
// write the data directory directly. It keeps the documented local workflows
// working — the coherence-doc CLI and the curl calls the Claude skills make
// against 127.0.0.1 with no credentials.
// Configuring COHERENCE_API_KEY is the operator asking for authenticated
// writes, so it disables this path entirely: local callers must then present
// the key, which the coherence-doc CLI reads from the same .env.
func (h *Handler) localCLI(r *http.Request) bool {
	if h.cfg.APIKey != "" {
		return false
	}
	host := r.RemoteAddr
	if !strings.HasPrefix(host, "127.0.0.1:") && !strings.HasPrefix(host, "[::1]:") {
		return false
	}
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-IP") != "" {
		return false
	}
	if h.cfg.RemoteUserJWTHeader != "" && r.Header.Get(h.cfg.RemoteUserJWTHeader) != "" {
		return false
	}
	if h.cfg.RemoteUserHeader != "" && r.Header.Get(h.cfg.RemoteUserHeader) != "" {
		return false
	}
	return true
}

// apiReadAllowed reports whether the caller may read document content through
// the API. It mirrors what serveStatic enforces for the same bytes: an
// allowlisted user, or any identified user when GUEST_ACCESS is on.
//
// /search, /list-folders and /comments return document content — titles,
// snippets, the folder tree, comment text — and had no check at all, so they
// bypassed the auth applied to the documents themselves. In a password-only
// deployment that was a full-text read of every doc with no credential.
func (h *Handler) apiReadAllowed(r *http.Request) bool {
	if h.apiKeyOK(r) || h.localCLI(r) {
		return true
	}
	if !h.apiWriteAllowed(r) {
		return false
	}
	if h.userAllowed(h.currentUser(r)) {
		return true
	}
	return h.cfg.GuestAccess
}

// requireReader writes a 401 and reports false when the caller may not read.
func (h *Handler) requireReader(w http.ResponseWriter, r *http.Request) bool {
	if h.apiReadAllowed(r) {
		return true
	}
	sendJSON(w, 401, map[string]any{"error": "not authorized"})
	return false
}

// requireOwner writes a 401 and reports false when the caller may not mutate.
func (h *Handler) requireOwner(w http.ResponseWriter, r *http.Request) bool {
	if h.apiOwnerWrite(r) {
		return true
	}
	sendJSON(w, 401, map[string]any{"error": "not authorized"})
	return false
}

func parseCookies(cookieHeader string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(cookieHeader, ";") {
		part = strings.TrimSpace(part)
		if k, v, ok := strings.Cut(part, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

var sanitizeNameRe = regexp.MustCompile(`[^a-zA-Z0-9_\-.]`)

// relFolderOf converts a validated absolute folder path back to the
// slash-separated form GenerateDoc expects. Handlers validated the sanitized
// path but then passed the caller's raw folder string to the generator, so the
// path checked and the path written could differ: the "already exists" guard
// tested one path and the write landed on another, and an unaddressable folder
// could be created from characters the validator strips.
func relFolderOf(dataDir, folderAbs string) string {
	dataDirAbs, err := filepath.Abs(dataDir)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(dataDirAbs, folderAbs)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// ── comment endpoints ──────────────────────────────────────────────────────

func (h *Handler) handleGetComments(w http.ResponseWriter, r *http.Request) {
	if !h.requireReader(w, r) {
		return
	}
	folder := r.URL.Query().Get("folder")
	file := r.URL.Query().Get("file")
	p := safeCommentPath(h.cfg.DataDir, folder, file)
	if p == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder or file"})
		return
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		sendJSON(w, 200, []any{})
		return
	}
	if err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	var comments []any
	json.Unmarshal(data, &comments)
	sendJSON(w, 200, comments)
}

func (h *Handler) handlePostComment(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := str(body["folder"])
	file := str(body["file"])
	text := strings.TrimSpace(str(body["text"]))
	quote := strings.TrimSpace(str(body["quote"]))
	if text == "" {
		sendJSON(w, 400, map[string]any{"error": "text required"})
		return
	}
	p := safeCommentPath(h.cfg.DataDir, folder, file)
	if p == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder or file"})
		return
	}
	os.MkdirAll(filepath.Dir(p), 0755)
	var comments []map[string]any
	if data, err := os.ReadFile(p); err == nil {
		json.Unmarshal(data, &comments)
	}
	entry := map[string]any{
		"ts":     time.Now().UTC().Format(time.RFC3339),
		"text":   text,
		"author": h.currentUser(r),
	}
	if quote != "" {
		entry["quote"] = quote
	}
	if rangeData, ok := body["range"]; ok && rangeData != nil {
		entry["range"] = rangeData
	}
	comments = append(comments, entry)
	out, _ := json.MarshalIndent(comments, "", "  ")
	os.WriteFile(p, out, 0644)
	h.ver.Nudge("comment on " + folder + "/" + file)
	sendJSON(w, 200, map[string]any{"ok": true, "entry": entry})
}

func (h *Handler) handleAcknowledgeComment(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := str(body["folder"])
	file := str(body["file"])
	ts := str(body["ts"])
	if ts == "" {
		sendJSON(w, 400, map[string]any{"error": "ts required"})
		return
	}
	p := safeCommentPath(h.cfg.DataDir, folder, file)
	if p == "" {
		sendJSON(w, 404, map[string]any{"error": "comment file not found"})
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		sendJSON(w, 404, map[string]any{"error": "comment file not found"})
		return
	}
	var comments []map[string]any
	json.Unmarshal(data, &comments)
	ackTs := time.Now().UTC().Format(time.RFC3339)
	matched := 0
	for _, c := range comments {
		if c["ts"] == ts {
			c["acknowledged"] = true
			c["ack_ts"] = ackTs
			matched++
		}
	}
	if matched == 0 {
		sendJSON(w, 404, map[string]any{"error": "comment not found"})
		return
	}
	out, _ := json.MarshalIndent(comments, "", "  ")
	os.WriteFile(p, out, 0644)
	h.ver.Nudge("acknowledge comment on " + folder + "/" + file)
	sendJSON(w, 200, map[string]any{"ok": true, "ack_ts": ackTs})
}

func (h *Handler) handleReplyComment(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := str(body["folder"])
	file := str(body["file"])
	ts := str(body["ts"])
	reply := strings.TrimSpace(str(body["reply"]))
	if folder == "" || file == "" || ts == "" || reply == "" {
		sendJSON(w, 400, map[string]any{"error": "folder, file, ts, and reply required"})
		return
	}
	p := safeCommentPath(h.cfg.DataDir, folder, file)
	if p == "" {
		sendJSON(w, 404, map[string]any{"error": "comment file not found"})
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		sendJSON(w, 404, map[string]any{"error": "comment file not found"})
		return
	}
	var comments []map[string]any
	json.Unmarshal(data, &comments)
	replyTs := time.Now().UTC().Format(time.RFC3339)
	matched := 0
	replyAuthor := h.currentUser(r)
	for _, c := range comments {
		if c["ts"] == ts {
			c["reply"] = reply
			c["reply_ts"] = replyTs
			c["reply_author"] = replyAuthor
			c["handled"] = true
			matched++
		}
	}
	if matched == 0 {
		sendJSON(w, 404, map[string]any{"error": "comment not found"})
		return
	}
	out, _ := json.MarshalIndent(comments, "", "  ")
	os.WriteFile(p, out, 0644)
	h.ver.Nudge("reply on " + folder + "/" + file)
	sendJSON(w, 200, map[string]any{"ok": true, "reply_ts": replyTs})
}

// handleAddReply appends a user reply to the replies[] array of a comment identified by ts.
// Any authenticated user (session or local) may reply; this is a peer thread, not a Claude reply.
func (h *Handler) handleAddReply(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := str(body["folder"])
	file := str(body["file"])
	ts := str(body["ts"])
	text := strings.TrimSpace(str(body["text"]))
	if folder == "" || file == "" || ts == "" || text == "" {
		sendJSON(w, 400, map[string]any{"error": "folder, file, ts, and text required"})
		return
	}
	p := safeCommentPath(h.cfg.DataDir, folder, file)
	if p == "" {
		sendJSON(w, 404, map[string]any{"error": "comment file not found"})
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		sendJSON(w, 404, map[string]any{"error": "comment file not found"})
		return
	}
	var comments []map[string]any
	json.Unmarshal(data, &comments)
	replyTs := time.Now().UTC().Format(time.RFC3339)
	author := h.currentUser(r)
	matched := 0
	for _, c := range comments {
		if c["ts"] == ts {
			var replies []any
			if existing, ok := c["replies"]; ok {
				if arr, ok := existing.([]any); ok {
					replies = arr
				}
			}
			replies = append(replies, map[string]any{
				"ts":     replyTs,
				"text":   text,
				"author": author,
			})
			c["replies"] = replies
			matched++
		}
	}
	if matched == 0 {
		sendJSON(w, 404, map[string]any{"error": "comment not found"})
		return
	}
	out, _ := json.MarshalIndent(comments, "", "  ")
	os.WriteFile(p, out, 0644)
	h.ver.Nudge("reply on " + folder + "/" + file)
	sendJSON(w, 200, map[string]any{"ok": true, "reply_ts": replyTs})
}

// handleDeleteComment removes a comment (and its entire thread) by ts.
func (h *Handler) handleDeleteComment(w http.ResponseWriter, r *http.Request) {
	// This previously exempted loopback callers. The server runs behind nginx
	// proxying to 127.0.0.1, so RemoteAddr is loopback for every internet
	// request and the exemption admitted everyone.
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := str(body["folder"])
	file := str(body["file"])
	ts := str(body["ts"])
	if folder == "" || file == "" || ts == "" {
		sendJSON(w, 400, map[string]any{"error": "folder, file, ts required"})
		return
	}
	p := safeCommentPath(h.cfg.DataDir, folder, file)
	if p == "" {
		sendJSON(w, 404, map[string]any{"error": "comment file not found"})
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		sendJSON(w, 404, map[string]any{"error": "comment file not found"})
		return
	}
	var comments []map[string]any
	json.Unmarshal(data, &comments)
	filtered := comments[:0]
	deleted := 0
	for _, c := range comments {
		if c["ts"] == ts {
			deleted++
		} else {
			filtered = append(filtered, c)
		}
	}
	if deleted == 0 {
		sendJSON(w, 404, map[string]any{"error": "comment not found"})
		return
	}
	out, _ := json.MarshalIndent(filtered, "", "  ")
	os.WriteFile(p, out, 0644)
	h.ver.Nudge("delete comment on " + folder + "/" + file)
	sendJSON(w, 200, map[string]any{"ok": true, "deleted": deleted})
}

// ── folder management ──────────────────────────────────────────────────────

func (h *Handler) handleListFolders(w http.ResponseWriter, r *http.Request) {
	if !h.requireReader(w, r) {
		return
	}
	var folders []string
	var recurse func(path, prefix string)
	recurse = func(path, prefix string) {
		entries, err := os.ReadDir(path)
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			rel := e.Name()
			if prefix != "" {
				rel = prefix + "/" + e.Name()
			}
			folders = append(folders, rel)
			recurse(filepath.Join(path, e.Name()), rel)
		}
	}
	recurse(h.cfg.DataDir, "")
	sort.Strings(folders)
	sendJSON(w, 200, map[string]any{"folders": folders})
}

func (h *Handler) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := strings.TrimSpace(str(body["folder"]))
	if folder == "" {
		sendJSON(w, 400, map[string]any{"error": "folder required"})
		return
	}
	fp := safeFolderPath(h.cfg.DataDir, folder)
	if fp == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder path"})
		return
	}
	if _, err := os.Stat(fp); err == nil {
		sendJSON(w, 409, map[string]any{"error": "folder already exists"})
		return
	}
	if err := os.MkdirAll(fp, 0755); err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	// Chmod ancestors up to DATA_DIR
	p := filepath.Dir(fp)
	dataDirAbs, _ := filepath.Abs(h.cfg.DataDir)
	for p != dataDirAbs && p != filepath.Dir(p) {
		os.Chmod(p, 0755)
		p = filepath.Dir(p)
	}
	h.reindex()
	h.ver.Nudge("create folder " + folder)
	sendJSON(w, 200, map[string]any{"ok": true, "folder": folder, "path": "/" + folder + "/"})
}

func (h *Handler) handleDeleteFolder(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := str(body["folder"])
	if folder == "" {
		sendJSON(w, 400, map[string]any{"error": "folder required"})
		return
	}
	fp := safeFolderPath(h.cfg.DataDir, folder)
	if fp == "" {
		sendJSON(w, 404, map[string]any{"error": "folder not found"})
		return
	}
	if _, err := os.Stat(fp); os.IsNotExist(err) {
		sendJSON(w, 404, map[string]any{"error": "folder not found"})
		return
	}
	if err := os.RemoveAll(fp); err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	h.reindex()
	h.ver.Nudge("delete folder " + folder)
	sendJSON(w, 200, map[string]any{"ok": true, "deleted": folder})
}

func (h *Handler) handleRenameFolder(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	oldFolder := strings.TrimSpace(str(body["folder"]))
	newName := strings.TrimSpace(str(body["new_name"]))
	if oldFolder == "" || newName == "" {
		sendJSON(w, 400, map[string]any{"error": "folder and new_name required"})
		return
	}
	newNameClean := strings.Trim(sanitizeNameRe.ReplaceAllString(newName, "-"), "-")
	if newNameClean == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid new name"})
		return
	}
	oldFp := safeFolderPath(h.cfg.DataDir, oldFolder)
	if oldFp == "" {
		sendJSON(w, 404, map[string]any{"error": "folder not found"})
		return
	}
	if _, err := os.Stat(oldFp); os.IsNotExist(err) {
		sendJSON(w, 404, map[string]any{"error": "folder not found"})
		return
	}
	newFp := filepath.Join(filepath.Dir(oldFp), newNameClean)
	if _, err := os.Stat(newFp); err == nil {
		sendJSON(w, 409, map[string]any{"error": "a folder with that name already exists"})
		return
	}
	dataDirAbs, _ := filepath.Abs(h.cfg.DataDir)
	oldRel, _ := filepath.Rel(dataDirAbs, oldFp)
	if err := os.Rename(oldFp, newFp); err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	newRel, _ := filepath.Rel(dataDirAbs, newFp)
	rewriteFolderLinks(newFp, oldRel, newRel)
	h.reindex()
	h.ver.Nudge("rename folder " + oldRel + " to " + newRel)
	sendJSON(w, 200, map[string]any{"ok": true, "new_folder": newRel, "path": "/" + newRel + "/"})
}

func (h *Handler) handleMoveFolder(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := strings.TrimSpace(str(body["folder"]))
	destParent := strings.TrimSpace(str(body["dest_parent"]))
	if folder == "" {
		sendJSON(w, 400, map[string]any{"error": "folder required"})
		return
	}
	srcFp := safeFolderPath(h.cfg.DataDir, folder)
	if srcFp == "" {
		sendJSON(w, 404, map[string]any{"error": "folder not found"})
		return
	}
	if _, err := os.Stat(srcFp); os.IsNotExist(err) {
		sendJSON(w, 404, map[string]any{"error": "folder not found"})
		return
	}
	var destParentFp string
	if destParent != "" {
		destParentFp = safeFolderPath(h.cfg.DataDir, destParent)
		if destParentFp == "" {
			sendJSON(w, 400, map[string]any{"error": "invalid dest_parent"})
			return
		}
		if _, err := os.Stat(destParentFp); os.IsNotExist(err) {
			sendJSON(w, 404, map[string]any{"error": "dest_parent not found"})
			return
		}
	} else {
		destParentFp = h.cfg.DataDir
	}
	newFp := filepath.Join(destParentFp, filepath.Base(srcFp))
	if newFp == srcFp {
		sendJSON(w, 400, map[string]any{"error": "source and destination are the same"})
		return
	}
	if _, err := os.Stat(newFp); err == nil {
		sendJSON(w, 409, map[string]any{"error": "a folder with that name already exists at destination"})
		return
	}
	dataDirAbs, _ := filepath.Abs(h.cfg.DataDir)
	newFpAbs, _ := filepath.Abs(newFp)
	if !strings.HasPrefix(newFpAbs, dataDirAbs+string(filepath.Separator)) {
		sendJSON(w, 400, map[string]any{"error": "destination outside data dir"})
		return
	}
	oldRel, _ := filepath.Rel(dataDirAbs, srcFp)
	if err := os.Rename(srcFp, newFp); err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	newRel, _ := filepath.Rel(dataDirAbs, newFp)
	rewriteFolderLinks(newFp, oldRel, newRel)
	h.reindex()
	h.ver.Nudge("move folder " + folder)
	sendJSON(w, 200, map[string]any{"ok": true, "new_folder": newRel, "path": "/" + newRel + "/"})
}

// ── doc management ─────────────────────────────────────────────────────────

func (h *Handler) handleDeleteDoc(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := str(body["folder"])
	file := strings.TrimSuffix(str(body["file"]), ".html")
	if folder == "" || file == "" {
		sendJSON(w, 400, map[string]any{"error": "folder and file required"})
		return
	}
	folderPath := safeFolderPath(h.cfg.DataDir, folder)
	if folderPath == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder"})
		return
	}
	fileClean := allowedFileRe.ReplaceAllString(file, "")
	docPath := filepath.Join(folderPath, fileClean+".html")
	commentsPath := filepath.Join(folderPath, fileClean+".comments.json")
	if _, err := os.Stat(docPath); os.IsNotExist(err) {
		sendJSON(w, 404, map[string]any{"error": "document not found"})
		return
	}
	os.Remove(docPath)
	os.Remove(commentsPath)
	h.reindex()
	h.ver.Nudge("delete " + folder + "/" + fileClean)
	sendJSON(w, 200, map[string]any{"ok": true, "deleted": folder + "/" + fileClean + ".html"})
}

func (h *Handler) handleRenameDoc(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := strings.TrimSpace(str(body["folder"]))
	filename := strings.TrimSpace(str(body["filename"]))
	newName := strings.TrimSpace(str(body["new_name"]))
	if folder == "" || filename == "" || newName == "" {
		sendJSON(w, 400, map[string]any{"error": "folder, filename, and new_name required"})
		return
	}
	fp, oldPath := safeDocPath(h.cfg.DataDir, folder, filename)
	if fp == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder or filename"})
		return
	}
	if _, err := os.Stat(oldPath); os.IsNotExist(err) {
		sendJSON(w, 404, map[string]any{"error": "document not found"})
		return
	}
	newNameClean := strings.Trim(sanitizeNameRe.ReplaceAllString(newName, "-"), "-")
	if !strings.HasSuffix(newNameClean, ".html") {
		newNameClean += ".html"
	}
	newPath := filepath.Join(fp, newNameClean)
	if _, err := os.Stat(newPath); err == nil {
		sendJSON(w, 409, map[string]any{"error": "a document with that name already exists"})
		return
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	oldStem := strings.TrimSuffix(filepath.Base(oldPath), ".html")
	newStem := strings.TrimSuffix(newNameClean, ".html")
	oldComments := filepath.Join(fp, oldStem+".comments.json")
	newComments := filepath.Join(fp, newStem+".comments.json")
	if _, err := os.Stat(oldComments); err == nil {
		os.Rename(oldComments, newComments)
	}
	patchDocVars(newPath, "", newStem)
	h.reindex()
	h.ver.Nudge("rename " + folder + "/" + oldStem + " to " + newStem)
	sendJSON(w, 200, map[string]any{"ok": true, "path": "/" + folder + "/" + newNameClean})
}

func (h *Handler) handleMoveDoc(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := strings.TrimSpace(str(body["folder"]))
	filename := strings.TrimSpace(str(body["filename"]))
	destFolder := strings.TrimSpace(str(body["dest_folder"]))
	if folder == "" || filename == "" || destFolder == "" {
		sendJSON(w, 400, map[string]any{"error": "folder, filename, and dest_folder required"})
		return
	}
	srcFp, srcPath := safeDocPath(h.cfg.DataDir, folder, filename)
	if srcFp == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder or filename"})
		return
	}
	if _, err := os.Stat(srcPath); os.IsNotExist(err) {
		sendJSON(w, 404, map[string]any{"error": "document not found"})
		return
	}
	dstFp := safeFolderPath(h.cfg.DataDir, destFolder)
	if dstFp == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid dest_folder"})
		return
	}
	if _, err := os.Stat(dstFp); os.IsNotExist(err) {
		sendJSON(w, 404, map[string]any{"error": "dest_folder not found"})
		return
	}
	dstPath := filepath.Join(dstFp, filepath.Base(srcPath))
	if dstPath == srcPath {
		sendJSON(w, 400, map[string]any{"error": "source and destination are the same"})
		return
	}
	if _, err := os.Stat(dstPath); err == nil {
		sendJSON(w, 409, map[string]any{"error": "a document with that name already exists at destination"})
		return
	}
	if err := os.Rename(srcPath, dstPath); err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	stem := strings.TrimSuffix(filepath.Base(srcPath), ".html")
	srcComments := filepath.Join(srcFp, stem+".comments.json")
	if _, err := os.Stat(srcComments); err == nil {
		os.Rename(srcComments, filepath.Join(dstFp, stem+".comments.json"))
	}
	patchDocVars(dstPath, destFolder, stem)
	h.reindex()
	newRel := "/" + destFolder + "/" + filepath.Base(srcPath)
	h.ver.Nudge("move " + folder + "/" + filepath.Base(srcPath) + " to " + destFolder)
	sendJSON(w, 200, map[string]any{"ok": true, "path": newRel})
}

func (h *Handler) handleReindex(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	h.reindex()
	sendJSON(w, 200, map[string]any{"ok": true})
}

func (h *Handler) handleCreateDoc(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := strings.TrimSpace(str(body["folder"]))
	title := strings.TrimSpace(str(body["title"]))
	filename := strings.TrimSpace(str(body["filename"]))
	content := str(body["content"])
	overwrite, _ := body["overwrite"].(bool)

	if folder == "" || title == "" {
		sendJSON(w, 400, map[string]any{"error": "folder and title required"})
		return
	}
	if filename == "" {
		filename = slugify(title) + ".html"
	}
	fp, dest := safeDocPath(h.cfg.DataDir, folder, filename)
	if fp == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder or filename"})
		return
	}
	if _, err := os.Stat(dest); err == nil && !overwrite {
		sendJSON(w, 409, map[string]any{"error": "file already exists", "filename": filepath.Base(dest)})
		return
	}
	docURL, genErr := docgen.GenerateDoc(h.dgCfg, relFolderOf(h.cfg.DataDir, fp), title, content, filepath.Base(dest))
	if genErr != nil {
		sendJSON(w, 500, map[string]any{"error": genErr.Error()})
		return
	}
	dataDirAbs, _ := filepath.Abs(h.cfg.DataDir)
	destAbs, _ := filepath.Abs(dest)
	rel, _ := filepath.Rel(dataDirAbs, destAbs)
	h.ver.Nudge("create " + folder + "/" + filepath.Base(dest))
	sendJSON(w, 200, map[string]any{"ok": true, "url": docURL, "path": "/" + rel})
}

func (h *Handler) handleUpdateDoc(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := strings.TrimSpace(str(body["folder"]))
	filename := strings.TrimSpace(str(body["filename"]))
	title := strings.TrimSpace(str(body["title"]))
	content := str(body["content"])
	if folder == "" || filename == "" {
		sendJSON(w, 400, map[string]any{"error": "folder and filename required"})
		return
	}
	fp, dest := safeDocPath(h.cfg.DataDir, folder, filename)
	if fp == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder or filename"})
		return
	}
	if _, err := os.Stat(dest); os.IsNotExist(err) {
		sendJSON(w, 404, map[string]any{"error": "document not found"})
		return
	}
	if title == "" {
		if data, err := os.ReadFile(dest); err == nil {
			if m := regexp.MustCompile(`<title>(.*?)</title>`).FindSubmatch(data); m != nil {
				title = strings.Split(strings.TrimSpace(string(m[1])), " — ")[0]
			}
		}
		if title == "" {
			title = strings.TrimSuffix(filepath.Base(dest), ".html")
		}
	}
	docURL, genErr := docgen.GenerateDoc(h.dgCfg, relFolderOf(h.cfg.DataDir, fp), title, content, filepath.Base(dest))
	if genErr != nil {
		sendJSON(w, 500, map[string]any{"error": genErr.Error()})
		return
	}
	h.ver.Nudge("update " + folder + "/" + filepath.Base(dest))
	sendJSON(w, 200, map[string]any{"ok": true, "url": docURL})
}

// ── session endpoints ──────────────────────────────────────────────────────

func (h *Handler) handleExcludeSession(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := str(body["folder"])
	sessionID := strings.TrimSpace(str(body["session_id"]))
	if folder == "" || sessionID == "" {
		sendJSON(w, 400, map[string]any{"error": "folder and session_id required"})
		return
	}
	sendJSON(w, 200, map[string]any{"ok": true, "excluded": sessionID})
}

var uuidRe = regexp.MustCompile(`^[0-9a-f\-]{36}$`)

func (h *Handler) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	folder := str(body["folder"])
	sessionID := strings.TrimSpace(str(body["session_id"]))
	if folder == "" || sessionID == "" {
		sendJSON(w, 400, map[string]any{"error": "folder and session_id required"})
		return
	}
	if !uuidRe.MatchString(sessionID) {
		sendJSON(w, 400, map[string]any{"error": "invalid session_id"})
		return
	}
	home, _ := os.UserHomeDir()
	projectsDir := filepath.Join(home, ".claude", "projects")
	var deletedFile string
	filepath.WalkDir(projectsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Name() == sessionID+".jsonl" {
			os.Remove(path)
			deletedFile = path
			return filepath.SkipAll
		}
		return nil
	})
	// Remove from sessions index
	idxPath := filepath.Join(home, ".claude", "sessions", "index.json")
	if data, err := os.ReadFile(idxPath); err == nil {
		var idx map[string]any
		if json.Unmarshal(data, &idx) == nil {
			if sessions, ok := idx["sessions"].([]any); ok {
				var kept []any
				for _, s := range sessions {
					if sm, ok := s.(map[string]any); ok {
						if sm["session_id"] != sessionID {
							kept = append(kept, s)
						}
					}
				}
				idx["sessions"] = kept
				if out, err := json.MarshalIndent(idx, "", "  "); err == nil {
					os.WriteFile(idxPath, out, 0644)
				}
			}
		}
	}
	sendJSON(w, 200, map[string]any{"ok": true, "deleted_file": deletedFile})
}

// ── search ─────────────────────────────────────────────────────────────────

var tagRe = regexp.MustCompile(`<[^>]+>`)
var wsRe = regexp.MustCompile(`\s+`)
var titleRe = regexp.MustCompile(`(?i)<title>([^<]*)</title>`)
var contentRe = regexp.MustCompile(`(?is)<(?:div|main)[^>]+class="[^"]*content[^"]*"[^>]*>(.*?)</(?:div|main)>`)

func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	if !h.requireReader(w, r) {
		return
	}
	q := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("q")))
	if q == "" || len(q) < 2 {
		sendJSON(w, 200, map[string]any{"results": []any{}, "query": q})
		return
	}
	terms := strings.Fields(q)
	type result struct {
		Folder  string `json:"folder"`
		File    string `json:"file"`
		Title   string `json:"title"`
		Snippet string `json:"snippet"`
		URL     string `json:"url"`
		Mtime   int64  `json:"mtime"`
	}
	var results []result
	dataDirAbs, _ := filepath.Abs(h.cfg.DataDir)
	filepath.WalkDir(dataDirAbs, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".html") || d.Name() == "index.html" {
			return nil
		}
		if len(results) >= 30 {
			return filepath.SkipAll
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		raw, _ := io.ReadAll(io.LimitReader(f, 40000))
		rawStr := string(raw)

		var title string
		if m := titleRe.FindStringSubmatch(rawStr); m != nil {
			title = html.UnescapeString(strings.TrimSpace(m[1]))
		} else {
			title = strings.TrimSuffix(d.Name(), ".html")
		}

		var bodyHTML string
		if m := contentRe.FindStringSubmatch(rawStr); m != nil {
			bodyHTML = m[1]
		} else {
			bodyHTML = rawStr
		}
		bodyText := wsRe.ReplaceAllString(tagRe.ReplaceAllString(html.UnescapeString(bodyHTML), " "), " ")
		bodyLower := strings.ToLower(bodyText)
		titleLower := strings.ToLower(title)

		for _, t := range terms {
			if !strings.Contains(titleLower, t) && !strings.Contains(bodyLower, t) {
				return nil
			}
		}

		snippet := ""
		if idx := strings.Index(bodyLower, terms[0]); idx >= 0 {
			start := idx - 60
			if start < 0 {
				start = 0
			}
			end := idx + 120
			if end > len(bodyLower) {
				end = len(bodyLower)
			}
			prefix := ""
			if start > 0 {
				prefix = "…"
			}
			suffix := ""
			if end < len(bodyLower) {
				suffix = "…"
			}
			snippet = prefix + strings.TrimSpace(bodyText[start:end]) + suffix
		} else {
			if len(bodyText) > 160 {
				snippet = bodyText[:160] + "…"
			} else {
				snippet = bodyText
			}
		}

		rel, _ := filepath.Rel(dataDirAbs, path)
		folderPath := ""
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) > 1 {
			folderPath = strings.Join(parts[:len(parts)-1], "/")
		}
		info, _ := d.Info()
		var mtime int64
		if info != nil {
			mtime = info.ModTime().UnixMilli()
		}
		results = append(results, result{
			Folder:  folderPath,
			File:    d.Name(),
			Title:   title,
			Snippet: snippet,
			URL:     "/" + filepath.ToSlash(rel),
			Mtime:   mtime,
		})
		return nil
	})
	sort.Slice(results, func(i, j int) bool { return results[i].Mtime > results[j].Mtime })
	if len(results) > 20 {
		results = results[:20]
	}
	sendJSON(w, 200, map[string]any{"results": results, "query": q})
}

// ── upload ─────────────────────────────────────────────────────────────────

func (h *Handler) handleUploadFile(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	ct := r.Header.Get("Content-Type")
	if !strings.Contains(ct, "multipart/form-data") {
		sendJSON(w, 400, map[string]any{"error": "multipart/form-data required"})
		return
	}
	if r.ContentLength > maxUploadBytes {
		sendJSON(w, 413, map[string]any{"error": "file too large (max 50MB)"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		sendJSON(w, 400, map[string]any{"error": "parse error: " + err.Error()})
		return
	}
	folder := strings.TrimSpace(r.FormValue("folder"))
	rename := strings.TrimSpace(r.FormValue("rename"))
	if folder == "" {
		sendJSON(w, 400, map[string]any{"error": "folder required"})
		return
	}
	fp := safeFolderPath(h.cfg.DataDir, folder)
	if fp == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder"})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "no file provided"})
		return
	}
	defer file.Close()
	logsDir := filepath.Join(fp, "logs")
	os.MkdirAll(logsDir, 0755)
	os.Chmod(fp, 0755)
	os.Chmod(logsDir, 0755)

	destName := sanitizeNameRe.ReplaceAllString(rename, "_")
	if destName == "" {
		destName = sanitizeNameRe.ReplaceAllString(header.Filename, "_")
	}
	destFile := filepath.Join(logsDir, destName)
	data, _ := io.ReadAll(file)
	if err := os.WriteFile(destFile, data, 0644); err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	dataDirAbs, _ := filepath.Abs(h.cfg.DataDir)
	rel, _ := filepath.Rel(dataDirAbs, destFile)
	h.reindex()
	h.ver.Nudge("upload " + filepath.ToSlash(rel))
	sendJSON(w, 200, map[string]any{"ok": true, "path": rel, "size": len(data)})
}

func (h *Handler) handleUploadImage(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	ct := r.Header.Get("Content-Type")
	if !strings.Contains(ct, "multipart/form-data") {
		sendJSON(w, 400, map[string]any{"error": "multipart/form-data required"})
		return
	}
	if r.ContentLength > maxImageBytes {
		sendJSON(w, 413, map[string]any{"error": "image too large (max 10MB)"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImageBytes)
	if err := r.ParseMultipartForm(maxImageBytes); err != nil {
		sendJSON(w, 400, map[string]any{"error": "parse error: " + err.Error()})
		return
	}
	folder := strings.TrimSpace(r.FormValue("folder"))
	if folder == "" {
		sendJSON(w, 400, map[string]any{"error": "folder required"})
		return
	}
	fp := safeFolderPath(h.cfg.DataDir, folder)
	if fp == "" {
		sendJSON(w, 400, map[string]any{"error": "invalid folder"})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "no file provided"})
		return
	}
	defer file.Close()

	data, _ := io.ReadAll(file)

	detectedMIME := http.DetectContentType(data)
	ext, ok := allowedImageTypes[detectedMIME]
	if !ok {
		sendJSON(w, 400, map[string]any{"error": "file must be a PNG, JPEG, GIF, or WebP image"})
		return
	}

	origBase := strings.TrimSuffix(header.Filename, filepath.Ext(header.Filename))
	base := sanitizeNameRe.ReplaceAllString(origBase, "_")
	if base == "" {
		base = "image"
	}
	destName := fmt.Sprintf("%d-%s%s", time.Now().UnixMilli(), base, ext)

	imagesDir := filepath.Join(fp, "images")
	if err := os.MkdirAll(imagesDir, 0755); err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	os.Chmod(imagesDir, 0755)
	os.Chmod(fp, 0755)

	destFile := filepath.Join(imagesDir, destName)
	if err := os.WriteFile(destFile, data, 0644); err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}

	dataDirAbs, _ := filepath.Abs(h.cfg.DataDir)
	rel, _ := filepath.Rel(dataDirAbs, destFile)
	urlPath := "/" + filepath.ToSlash(rel)
	h.ver.Nudge("upload image " + filepath.ToSlash(rel))
	sendJSON(w, 200, map[string]any{
		"ok":       true,
		"path":     urlPath,
		"markdown": fmt.Sprintf("![image](%s)", urlPath),
		"size":     len(data),
	})
}

// ── auth ───────────────────────────────────────────────────────────────────

func (h *Handler) handleAuthCheck(w http.ResponseWriter, r *http.Request) {
	cfg := h.loadAuthConfig()
	if cfg == nil {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(200)
		return
	}
	origURI := r.Header.Get("X-Original-URI")
	if origURI == "" {
		origURI = r.URL.String()
	}
	parsed, _ := url.Parse(origURI)
	origPath := parsed.Path
	shareToken := parsed.Query().Get("share")
	if shareToken != "" {
		if auth.CheckShare(h.cfg.SharesFile, shareToken, origPath) {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(200)
			return
		}
	}
	if h.sessionOK(r) {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(200)
	} else {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(401)
	}
}

const loginPage = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Sign in — coherence</title>
<style>
*,*::before,*::after{box-sizing:border-box;margin:0;padding:0}
body{background:#f6f8fa;color:#1f2328;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;display:flex;align-items:center;justify-content:center;min-height:100vh;padding:20px}
.card{background:#ffffff;border:1px solid #d0d7de;border-radius:8px;padding:32px 36px;width:100%;max-width:360px;box-shadow:0 1px 3px rgba(31,35,40,.12)}
.logo{display:flex;align-items:center;gap:8px;margin-bottom:24px;text-decoration:none;color:#1f2328}
.logo-sep{color:#d0d7de;font-size:20px;font-weight:100;margin:0 2px;line-height:1}
.logo-name{font-size:14px;font-weight:600;color:#57606a}
h1{font-size:18px;font-weight:600;margin-bottom:20px;color:#1f2328}
label{display:block;font-size:13px;color:#57606a;margin-bottom:5px}
input[type=password]{width:100%;background:#ffffff;border:1px solid #d0d7de;border-radius:6px;color:#1f2328;font-size:14px;padding:8px 12px;outline:none;transition:border-color .15s}
input[type=password]:focus{border-color:#0969da;box-shadow:0 0 0 3px rgba(9,105,218,.15)}
.btn{display:block;width:100%;margin-top:16px;background:#0969da;border:1px solid rgba(0,0,0,.1);color:#fff;border-radius:6px;padding:8px 18px;font-size:14px;font-weight:600;cursor:pointer;transition:background .15s}
.btn:hover{background:#0860ca}
.error{background:rgba(207,34,46,.08);border:1px solid rgba(207,34,46,.3);color:#cf222e;border-radius:6px;padding:10px 14px;font-size:13px;margin-bottom:16px}
</style>
</head>
<body>
<div class="card">
  <a class="logo" href="/">
    <svg width="22" height="22" viewBox="0 0 22 22" fill="none" xmlns="http://www.w3.org/2000/svg"><rect x="4" y="2" width="11" height="14" rx="2" fill="#0969da" opacity="0.15"/><rect x="4" y="2" width="11" height="14" rx="2" stroke="#0969da" stroke-width="1.5"/><rect x="7" y="6" width="14" height="14" rx="2" fill="#ffffff" stroke="#0969da" stroke-width="1.5"/><path d="M13 10.5l-2.5 3.5h2l-1 3.5 3.5-4.5h-2.2l1.2-2.5z" fill="#0969da"/></svg>
    <span class="logo-sep">/</span>
    <span class="logo-name">coherence</span>
  </a>
  <h1>Sign in</h1>
  __ERROR_HTML__
  <form method="POST" action="/auth/login">
    <input type="hidden" name="next" value="__NEXT_URL__">
    <label for="pw">Password</label>
    <input type="password" id="pw" name="password" autofocus autocomplete="current-password">
    <button class="btn" type="submit">Sign in</button>
  </form>
</div>
</body>
</html>`

func (h *Handler) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	nextURL := r.URL.Query().Get("next")
	if nextURL == "" {
		nextURL = "/"
	}
	errMsg := r.URL.Query().Get("error")
	errHTML := ""
	if errMsg != "" {
		errHTML = `<div class="error">` + html.EscapeString(errMsg) + `</div>`
	}
	page := strings.ReplaceAll(loginPage, "__NEXT_URL__", html.EscapeString(nextURL))
	page = strings.ReplaceAll(page, "__ERROR_HTML__", errHTML)
	sendHTML(w, 200, page)
}

func (h *Handler) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	pw := r.FormValue("password")
	nextU := r.FormValue("next")
	if nextU == "" {
		nextU = "/"
	}
	cfg := h.loadAuthConfig()
	if cfg == nil {
		http.Redirect(w, r, "/auth/login?error=Auth+not+configured&next="+url.QueryEscape(nextU), http.StatusFound)
		return
	}
	pwHash := auth.HashPassword(pw)
	if !auth.ConstantTimeEqual(pwHash, cfg.PasswordHash) {
		http.Redirect(w, r, "/auth/login?error=Incorrect+password&next="+url.QueryEscape(nextU), http.StatusFound)
		return
	}
	token := auth.MakeSessionToken(cfg.SessionSecret)
	cookie := fmt.Sprintf("docs_session=%s; Path=/; Max-Age=%d; HttpOnly; SameSite=Lax; Secure", token, sessionTTL)
	w.Header().Set("Set-Cookie", cookie)
	http.Redirect(w, r, nextU, http.StatusFound)
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Set-Cookie", "docs_session=; Path=/; Max-Age=0; HttpOnly; SameSite=Lax; Secure")
	http.Redirect(w, r, "/auth/login", http.StatusFound)
}

func (h *Handler) handleShareCheck(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	path := r.URL.Query().Get("path")
	if path == "" {
		path = "/"
	}
	if auth.CheckShare(h.cfg.SharesFile, token, path) {
		sendJSON(w, 200, map[string]any{"ok": true})
	} else {
		sendJSON(w, 403, map[string]any{"ok": false, "error": "invalid or expired token"})
	}
}

func (h *Handler) handleShareCreate(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwner(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		sendJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	path := strings.TrimSpace(str(body["path"]))
	if path == "" {
		path = "/"
	}
	days := 30
	if d, ok := body["days"]; ok {
		switch v := d.(type) {
		case float64:
			days = int(v)
		case string:
			days, _ = strconv.Atoi(v)
		}
	}
	if days < 1 {
		days = 1
	}
	if days > 365 {
		days = 365
	}
	token, expires, err := auth.CreateShare(h.cfg.SharesFile, path, days)
	if err != nil {
		sendJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	expDt := time.Unix(expires, 0).Format("Jan 02, 2006")
	sendJSON(w, 200, map[string]any{
		"token":   token,
		"url":     h.cfg.DocBase + path + "?share=" + token,
		"expires": expDt,
		"days":    days,
		"path":    path,
	})
}

// ── user identity ──────────────────────────────────────────────────────────

// currentUser returns the caller's identity, or "anonymous".
//
// Only a *verified* identity is ever returned, because this value authorizes
// mutations and is recorded as the author of comments. An identity asserted by
// a header nobody signed is not an identity: it previously meant that sending
// "X-Remote-User: <any allowlisted address>" granted full owner authority, and
// that a hand-made unsigned JWT did the same.
//
// Two header forms are recognised:
//
//	REMOTE_USER_JWT_HEADER    an AWS ALB OIDC token, signature-checked against
//	                          the pinned load balancer (REMOTE_USER_JWT_SIGNER).
//	                          Unpinned or unverifiable means anonymous.
//	REMOTE_USER_HEADER        a bare identity, trusted only when the operator
//	                          sets REMOTE_USER_HEADER_TRUSTED=true to assert
//	                          that the proxy overwrites any client-sent copy.
func (h *Handler) currentUser(r *http.Request) string {
	if h.cfg.RemoteUserJWTHeader != "" {
		if token := r.Header.Get(h.cfg.RemoteUserJWTHeader); token != "" {
			email, err := h.jwtVerifier().Email(token)
			if err == nil && email != "" {
				return email
			}
			// Log once per rejection: a misconfigured signer otherwise looks
			// exactly like "nobody is logged in".
			h.logJWTRejection(err)
		}
	}
	if h.cfg.RemoteUserHeaderTrusted && h.cfg.RemoteUserHeader != "" {
		if user := strings.TrimSpace(r.Header.Get(h.cfg.RemoteUserHeader)); user != "" {
			return user
		}
	}
	return "anonymous"
}

// jwtVerifier builds the ALB token verifier once, on first use. A nil result
// verifies nothing, which is the correct behaviour when no signer is pinned.
func (h *Handler) jwtVerifier() *auth.ALBVerifier {
	h.verifierOnce.Do(func() {
		if h.cfg.RemoteUserJWTSigner == "" {
			log.Printf("auth: %s is set but REMOTE_USER_JWT_SIGNER is not — "+
				"tokens cannot be verified, so no request will be treated as identified",
				h.cfg.RemoteUserJWTHeader)
			return
		}
		v, err := auth.NewALBVerifier(h.cfg.RemoteUserJWTSigner)
		if err != nil {
			log.Printf("auth: REMOTE_USER_JWT_SIGNER is unusable (%v) — tokens will not be verified", err)
			return
		}
		h.verifier = v
		log.Printf("auth: verifying OIDC tokens signed by %s", v.SignerARN())
	})
	return h.verifier
}

// logJWTRejection reports a verification failure at most once every 30s, so a
// stream of bad tokens cannot flood the journal while a real misconfiguration
// still shows up promptly.
func (h *Handler) logJWTRejection(err error) {
	h.jwtLogMu.Lock()
	defer h.jwtLogMu.Unlock()
	if time.Since(h.jwtLoggedAt) < 30*time.Second {
		return
	}
	h.jwtLoggedAt = time.Now()
	log.Printf("auth: rejected OIDC token: %v", err)
}

// userAllowed checks the user against the configured allowlist.
// When no allowlist is configured, all non-anonymous users are allowed.
// The check is skipped entirely (returns true) when neither AllowedUsers
// nor AllowedDomain is set, preserving open-access for no-proxy deployments.
func (h *Handler) userAllowed(user string) bool {
	if len(h.cfg.AllowedUsers) == 0 && h.cfg.AllowedDomain == "" {
		return true
	}
	if user == "anonymous" {
		return false
	}
	for _, u := range h.cfg.AllowedUsers {
		if strings.EqualFold(u, user) {
			return true
		}
	}
	if h.cfg.AllowedDomain != "" {
		return strings.HasSuffix(strings.ToLower(user), "@"+strings.ToLower(h.cfg.AllowedDomain))
	}
	return false
}

// ── static file serving ────────────────────────────────────────────────────

func (h *Handler) serveAsset(w http.ResponseWriter, r *http.Request, relPath string) {
	relPath = strings.TrimLeft(relPath, "/")
	assetsDir := filepath.Join(h.cfg.CoherenceHome, "www", "assets")
	fp, err := filepath.Abs(filepath.Join(assetsDir, relPath))
	if err != nil {
		w.WriteHeader(403)
		return
	}
	assetsDirAbs, _ := filepath.Abs(assetsDir)
	if !strings.HasPrefix(fp, assetsDirAbs+string(filepath.Separator)) {
		w.WriteHeader(403)
		return
	}
	info, err := os.Stat(fp)
	if err != nil || !info.Mode().IsRegular() {
		w.WriteHeader(404)
		return
	}
	mimeType := mime.TypeByExtension(filepath.Ext(fp))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	data, err := os.ReadFile(fp)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-cache, must-revalidate")
	w.WriteHeader(200)
	w.Write(data)
}

func (h *Handler) serveStatic(w http.ResponseWriter, r *http.Request, path string) {
	shareToken := r.URL.Query().Get("share")

	cfg := h.loadAuthConfig()
	if cfg != nil {
		if shareToken != "" {
			if !auth.CheckShare(h.cfg.SharesFile, shareToken, path) && !h.sessionOK(r) {
				http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(path), http.StatusFound)
				return
			}
		} else if !h.sessionOK(r) {
			http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(path), http.StatusFound)
			return
		}
	}

	// Allowlist check — only enforced when ALLOWED_USERS or ALLOWED_DOMAIN is configured.
	// Share tokens always bypass this check. When GUEST_ACCESS=true, authenticated
	// non-allowed users are served the page in read-only mode instead of getting 403.
	user := h.currentUser(r)
	validShare := shareToken != "" && auth.CheckShare(h.cfg.SharesFile, shareToken, path)
	// A share token grants read access to one path, never write: apiOwnerWrite
	// does not consult shares. Reporting isOwner for a share recipient rendered
	// the edit, history and share controls and then 401'd on every click.
	isOwner := h.userAllowed(user) && !validShare
	if !isOwner && !h.cfg.GuestAccess {
		sendHTML(w, 403, "<h1>403 Forbidden</h1><p>Your account is not authorized.</p>")
		return
	}

	// Resolve path to file
	var parts []string
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || seg == ".." {
			continue
		}
		// Nothing dot-prefixed is ever a document. Refusing the whole class
		// keeps metadata — a stray .git, an editor backup, a dotfile dropped in
		// the tree by a tool — from being served as content.
		if strings.HasPrefix(seg, ".") {
			w.WriteHeader(404)
			return
		}
		parts = append(parts, seg)
	}
	var fp string
	if len(parts) == 0 {
		fp = filepath.Join(h.cfg.DataDir, "index.html")
	} else {
		candidate := filepath.Join(append([]string{h.cfg.DataDir}, parts...)...)
		info, err := os.Stat(candidate)
		if err == nil && info.IsDir() {
			fp = filepath.Join(candidate, "index.html")
		} else if filepath.Ext(candidate) == "" {
			fp = candidate + ".html"
		} else {
			fp = candidate
		}
	}

	dataDirAbs, _ := filepath.Abs(h.cfg.DataDir)
	fpAbs, err := filepath.Abs(fp)
	if err != nil || !strings.HasPrefix(fpAbs, dataDirAbs) {
		w.WriteHeader(403)
		return
	}
	data, err := os.ReadFile(fpAbs)
	if err != nil {
		w.WriteHeader(404)
		return
	}
	mimeType := mime.TypeByExtension(filepath.Ext(fpAbs))
	if mimeType == "" {
		mimeType = "text/html"
	}
	// Documents are rendered from markdown that permits a whitelist of raw HTML
	// tags with arbitrary attributes, so an event handler can reach the page.
	// A CSP without 'unsafe-inline' for scripts would break the generator's own
	// inline bootstrap, so this blocks the attribute vector specifically while
	// still allowing the inline <script> blocks the template emits.
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; "+
			"script-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net; "+
			"style-src 'self' 'unsafe-inline'; "+
			"img-src 'self' data:; "+
			"connect-src 'self'; "+
			"object-src 'none'; "+
			"base-uri 'none'; "+
			"frame-ancestors 'self'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	if strings.Contains(mimeType, "html") {
		userJSON, _ := json.Marshal(user)
		ownerJSON, _ := json.Marshal(isOwner)
		inject := []byte(`<script>window.REMOTE_USER=` + string(userJSON) + `;window.IS_OWNER=` + string(ownerJSON) + `;</script>`)
		data = bytes.Replace(data, []byte("</head>"), append(inject, []byte("</head>")...), 1)
		// Rewrite stale asset version query params so cached HTML always loads current JS/CSS.
		data = assetVerRe.ReplaceAll(data, []byte(`${1}`+docgen.AssetVer))
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(200)
	w.Write(data)
}

// ── internal helpers ───────────────────────────────────────────────────────

func str(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

var slugRe = regexp.MustCompile(`[^a-zA-Z0-9]+`)

func slugify(s string) string {
	return strings.Trim(slugRe.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

func patchDocVars(path, folder, filenameStem string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	s := string(data)
	if folder != "" {
		folderJSON, _ := json.Marshal(folder)
		s = regexp.MustCompile(`(window\.DOC_FOLDER\s*=\s*)"[^"]*"`).
			ReplaceAllString(s, `${1}`+string(folderJSON))
	}
	if filenameStem != "" {
		stemJSON, _ := json.Marshal(filenameStem)
		s = regexp.MustCompile(`(window\.DOC_FILE\s*=\s*)"[^"]*"`).
			ReplaceAllString(s, `${1}`+string(stemJSON))
	}
	os.WriteFile(path, []byte(s), 0644)
}

func rewriteFolderLinks(folderPath, oldRel, newRel string) {
	oldSeg := "/" + strings.Trim(oldRel, "/") + "/"
	newSeg := "/" + strings.Trim(newRel, "/") + "/"
	docFolderRe := regexp.MustCompile(`(window\.DOC_FOLDER\s*=\s*)"[^"]*"`)
	// Walk the whole moved tree: a page in a subfolder carries its own DOC_FOLDER and
	// links through the old prefix too, and a top-level-only rewrite leaves both stale.
	filepath.WalkDir(folderPath, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".html") || d.Name() == "index.html" {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		folder := strings.Trim(newRel, "/")
		if sub, _ := filepath.Rel(folderPath, filepath.Dir(p)); sub != "." {
			folder += "/" + filepath.ToSlash(sub)
		}
		folderJSON, _ := json.Marshal(folder)
		s := string(data)
		// A doc with no internal cross-links still carries window.DOC_FOLDER, which the
		// browser posts comments against — so never skip on the link segment alone.
		updated := strings.ReplaceAll(s, oldSeg, newSeg)
		updated = docFolderRe.ReplaceAllString(updated, `${1}`+string(folderJSON))
		if updated != s {
			os.WriteFile(p, []byte(updated), 0644)
		}
		return nil
	})
}
