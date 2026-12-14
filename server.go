package main

import (
	"archive/zip"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

// partSuffix marks a file that is still being uploaded. Such files are hidden
// from listings and zips and renamed into place when the last chunk arrives.
const partSuffix = ".scopy-part"

var errBadPath = errors.New("bad path")

// server serves one folder. Every file operation goes through root, an
// os.Root, which refuses any path that would leave the folder: "..",
// absolute paths, and symlinks that point outside it.
type server struct {
	root    *os.Root
	name    string // what the folder is called in the UI
	write   bool   // allow upload, mkdir, rename, delete
	token   string
	cookie  string // cookie name, unique per token
	secure  bool   // mark the cookie Secure (served over https)
	trustCF bool   // trust CF-Connecting-IP (only behind the tunnel)
	logf    func(format string, args ...any)
	mux     *http.ServeMux

	partsMu sync.Mutex
	parts   map[string]bool // unfinished uploads this run started
}

func newServer(root *os.Root, name, token string, write, behindTunnel bool, logf func(string, ...any)) *server {
	sum := sha256.Sum256([]byte(token))
	s := &server{
		root:    root,
		name:    name,
		write:   write,
		token:   token,
		cookie:  "scopy_" + hex.EncodeToString(sum[:4]),
		secure:  behindTunnel,
		trustCF: behindTunnel,
		logf:    logf,
		mux:     http.NewServeMux(),
		parts:   map[string]bool{},
	}
	if s.logf == nil {
		s.logf = func(string, ...any) {}
	}
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
	s.mux.HandleFunc("GET /api/info", s.handleInfo)
	s.mux.HandleFunc("GET /api/list", s.handleList)
	s.mux.HandleFunc("GET /dl", s.handleDownload)
	s.mux.HandleFunc("GET /zip", s.handleZip)
	s.mux.HandleFunc("PUT /api/upload", s.handleUpload)
	s.mux.HandleFunc("POST /api/mkdir", s.handleMkdir)
	s.mux.HandleFunc("POST /api/rename", s.handleRename)
	s.mux.HandleFunc("DELETE /api/delete", s.handleDelete)
	return s
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")

	if r.URL.Path == "/healthz" {
		io.WriteString(w, "ok\n")
		return
	}

	if key := r.URL.Query().Get("key"); key != "" {
		if !s.validKey(key) {
			s.deny(w)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     s.cookie,
			Value:    s.token,
			Path:     "/",
			HttpOnly: true,
			Secure:   s.secure,
			SameSite: http.SameSiteLaxMode,
		})
		if r.URL.Path == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			s.logf("%-9s the link   (%s)", "opened", s.clientIP(r))
			// Take the key out of the address bar.
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
	} else if !s.authorized(r) {
		s.deny(w)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		// A page on another site can't add this header without a CORS
		// preflight, and we never answer one, so this blocks CSRF.
		if r.Header.Get("X-Scopy") != "1" {
			httpError(w, http.StatusForbidden, "missing X-Scopy header")
			return
		}
		if !s.write {
			httpError(w, http.StatusForbidden, "this folder is shared read-only")
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func (s *server) validKey(k string) bool {
	return subtle.ConstantTimeCompare([]byte(k), []byte(s.token)) == 1
}

func (s *server) authorized(r *http.Request) bool {
	if c, err := r.Cookie(s.cookie); err == nil && s.validKey(c.Value) {
		return true
	}
	if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") {
		return s.validKey(strings.TrimPrefix(a, "Bearer "))
	}
	return false
}

func (s *server) deny(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	io.WriteString(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>scopy</title><body style="font:16px system-ui,sans-serif;max-width:32em;margin:15vh auto;padding:0 1em">
<h1 style="font-size:1.3em">This link doesn't open anything</h1>
<p>The link is incomplete, or the person who shared it has stopped sharing.
Ask them for the full link; it ends in <code>?key=…</code>.</p>`)
}

func (s *server) clientIP(r *http.Request) string {
	if s.trustCF {
		if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *server) logAction(r *http.Request, action, p string) {
	s.logf("%-9s %s   (%s)", action, displayPath(p), s.clientIP(r))
}

func displayPath(p string) string {
	if p == "." {
		return "/"
	}
	return p
}

// cleanPath turns a path from a request into a clean slash-separated path
// relative to the shared folder; "." is the folder itself. It rejects ".."
// outright rather than resolving it. os.Root is the real guard; this is the
// first line.
func cleanPath(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", errBadPath
	}
	if runtime.GOOS == "windows" {
		p = strings.ReplaceAll(p, `\`, "/")
		// Drive letters and alternate data streams.
		if strings.Contains(p, ":") {
			return "", errBadPath
		}
	}
	p = strings.TrimLeft(p, "/")
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", errBadPath
		}
	}
	c := path.Clean("/" + p)[1:]
	if c == "" {
		return ".", nil
	}
	return c, nil
}

func osPath(rel string) string { return filepath.FromSlash(rel) }

func (s *server) pathParam(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	p, err := cleanPath(r.URL.Query().Get(name))
	if err != nil {
		httpError(w, http.StatusBadRequest, "bad path")
		return "", false
	}
	return p, true
}

func httpError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// fail answers with a status that fits err, without echoing the error text,
// which could name the folder's absolute path. The details go to the terminal.
func (s *server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		httpError(w, http.StatusNotFound, "not found")
	case errors.Is(err, fs.ErrExist):
		httpError(w, http.StatusConflict, "already exists")
	case errors.Is(err, fs.ErrPermission):
		httpError(w, http.StatusForbidden, "permission denied")
	default:
		s.logf("%-9s %v", "error", err)
		httpError(w, http.StatusBadRequest, "that didn't work")
	}
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; "+
		"connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	w.Write(indexHTML)
}

func (s *server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":    s.name,
		"write":   s.write,
		"version": version,
	})
}

type entry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // Unix milliseconds
}

func (s *server) handleList(w http.ResponseWriter, r *http.Request) {
	rel, ok := s.pathParam(w, r, "path")
	if !ok {
		return
	}
	f, err := s.root.Open(osPath(rel))
	if err != nil {
		s.fail(w, err)
		return
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.IsDir() {
		httpError(w, http.StatusBadRequest, "not a folder")
		return
	}
	des, err := f.ReadDir(-1)
	if err != nil {
		s.fail(w, err)
		return
	}
	entries := make([]entry, 0, len(des))
	for _, de := range des {
		name := de.Name()
		if strings.HasSuffix(name, partSuffix) {
			continue
		}
		// Stat follows symlinks, but only inside the folder: a link that
		// points outside fails here and is left out.
		fi, err := s.root.Stat(osPath(path.Join(rel, name)))
		if err != nil || !(fi.IsDir() || fi.Mode().IsRegular()) {
			continue
		}
		e := entry{Name: name, Dir: fi.IsDir(), MTime: fi.ModTime().UnixMilli()}
		if !e.Dir {
			e.Size = fi.Size()
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Dir != entries[j].Dir {
			return entries[i].Dir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	if rel != "." {
		s.logAction(r, "browse", rel)
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": rel, "entries": entries})
}

// Types the browser may show in place. Anything else is either shown as
// plain text (when it is text) or downloaded.
var inlineTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".avif": "image/avif", ".bmp": "image/bmp", ".ico": "image/x-icon",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime", ".ogv": "video/ogg",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".aac": "audio/aac", ".wav": "audio/wav",
	".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg", ".flac": "audio/flac",
	".pdf": "application/pdf",
}

func (s *server) handleDownload(w http.ResponseWriter, r *http.Request) {
	rel, ok := s.pathParam(w, r, "path")
	if !ok {
		return
	}
	f, err := s.root.Open(osPath(rel))
	if err != nil {
		s.fail(w, err)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		s.fail(w, err)
		return
	}
	if !fi.Mode().IsRegular() {
		httpError(w, http.StatusBadRequest, "not a file; download folders as zip")
		return
	}
	name := path.Base(rel)
	h := w.Header()
	// Even if something is shown in place, it runs in a sandbox with no
	// access to this site. Chrome's PDF viewer won't load in a sandbox, and
	// PDFs can't reach the page anyway.
	ctype, inline := "application/octet-stream", false
	if r.URL.Query().Get("inline") == "1" {
		if t, ok := inlineTypes[strings.ToLower(path.Ext(name))]; ok {
			ctype, inline = t, true
		} else if looksLikeText(f) {
			ctype, inline = "text/plain; charset=utf-8", true
		}
	}
	if ctype != "application/pdf" {
		h.Set("Content-Security-Policy", "sandbox")
	}
	h.Set("Content-Type", ctype)
	disp := "attachment"
	if inline {
		disp = "inline"
	}
	h.Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": name}))
	if r.Header.Get("Range") == "" || r.Header.Get("Range") == "bytes=0-" {
		s.logAction(r, "download", rel)
	}
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

func looksLikeText(f *os.File) bool {
	buf := make([]byte, 512)
	n, _ := f.ReadAt(buf, 0)
	return strings.HasPrefix(http.DetectContentType(buf[:n]), "text/")
}

func (s *server) handleZip(w http.ResponseWriter, r *http.Request) {
	rel, ok := s.pathParam(w, r, "path")
	if !ok {
		return
	}
	fi, err := s.root.Stat(osPath(rel))
	if err != nil {
		s.fail(w, err)
		return
	}
	if !fi.IsDir() {
		httpError(w, http.StatusBadRequest, "not a folder")
		return
	}
	top := s.name
	if rel != "." {
		top = path.Base(rel)
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": top + ".zip"}))
	s.logAction(r, "zip", rel)
	if err := writeZip(w, s.root.FS(), rel, top); err != nil {
		s.logf("%-9s %s: %v", "zip", displayPath(rel), err)
	}
}

// writeZip writes the folder dir of fsys as a zip whose entries all sit
// under top/. Entries it can't read, such as symlinks pointing outside the
// shared folder, are left out rather than ending the zip. Symlinked folders
// are not followed.
func writeZip(w io.Writer, fsys fs.FS, dir, top string) error {
	zw := zip.NewWriter(w)
	err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir {
				return err
			}
			return nil
		}
		name := top
		if p != dir {
			if dir == "." {
				name = top + "/" + p
			} else {
				name = top + "/" + strings.TrimPrefix(p, dir+"/")
			}
		}
		if d.IsDir() {
			_, err := zw.CreateHeader(&zip.FileHeader{Name: name + "/", Method: zip.Store, Modified: modTime(d)})
			return err
		}
		if strings.HasSuffix(p, partSuffix) {
			return nil
		}
		f, err := fsys.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		hdr, err := zip.FileInfoHeader(fi)
		if err != nil {
			return nil
		}
		hdr.Name = name
		hdr.Method = zip.Deflate
		zf, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		_, err = io.Copy(zf, f)
		return err
	})
	if err != nil {
		return err
	}
	return zw.Close()
}

func modTime(d fs.DirEntry) time.Time {
	if fi, err := d.Info(); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// handleUpload receives a file in chunks, because Cloudflare refuses request
// bodies over 100 MB. Chunks are appended to name.scopy-part; offset must
// match what is there already. The chunk with final=1 must bring the file
// to size bytes, and then the part file is renamed into place.
func (s *server) handleUpload(w http.ResponseWriter, r *http.Request) {
	rel, ok := s.pathParam(w, r, "path")
	if !ok {
		return
	}
	q := r.URL.Query()
	if rel == "." || strings.HasSuffix(rel, partSuffix) {
		httpError(w, http.StatusBadRequest, "bad file name")
		return
	}
	offset, err1 := strconv.ParseInt(q.Get("offset"), 10, 64)
	size, err2 := strconv.ParseInt(q.Get("size"), 10, 64)
	if err1 != nil || err2 != nil || offset < 0 || size < offset {
		httpError(w, http.StatusBadRequest, "bad offset or size")
		return
	}
	final := q.Get("final") == "1"
	overwrite := q.Get("overwrite") == "1"
	target, part := osPath(rel), osPath(rel+partSuffix)

	if dir := path.Dir(rel); dir != "." {
		if err := s.root.MkdirAll(osPath(dir), 0o755); err != nil {
			s.fail(w, err)
			return
		}
	}

	var f *os.File
	var err error
	if offset == 0 {
		if !overwrite {
			if _, err := s.root.Lstat(target); err == nil {
				httpError(w, http.StatusConflict, "exists")
				return
			}
		}
		f, err = s.root.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err == nil {
			s.trackPart(part, true)
		}
	} else {
		f, err = s.root.OpenFile(part, os.O_WRONLY, 0)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		s.fail(w, err)
		return
	}
	if fi.Size() != offset {
		f.Close()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "offset", "size": fi.Size()})
		return
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		s.fail(w, err)
		return
	}
	n, err := io.Copy(f, io.LimitReader(r.Body, size-offset))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		s.logf("%-9s %s: %v", "upload", rel, err)
		httpError(w, http.StatusBadRequest, "upload interrupted")
		return
	}
	got := offset + n
	if !final {
		writeJSON(w, http.StatusOK, map[string]any{"size": got})
		return
	}
	if got != size {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "offset", "size": got})
		return
	}
	if fi, err := s.root.Lstat(target); err == nil {
		if !overwrite || fi.IsDir() {
			httpError(w, http.StatusConflict, "exists")
			return
		}
	}
	err = s.root.Rename(part, target)
	if err != nil && overwrite && runtime.GOOS == "windows" {
		// In case Windows won't rename onto an existing file.
		if s.root.Remove(target) == nil {
			err = s.root.Rename(part, target)
		}
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.trackPart(part, false)
	s.logAction(r, "upload", fmt.Sprintf("%s (%s)", rel, humanSize(size)))
	writeJSON(w, http.StatusOK, map[string]any{"size": got})
}

func (s *server) trackPart(part string, open bool) {
	s.partsMu.Lock()
	defer s.partsMu.Unlock()
	if open {
		s.parts[part] = true
	} else {
		delete(s.parts, part)
	}
}

// removeUnfinished deletes the part files of uploads this run started but
// never finished, so an abandoned upload doesn't leave junk in the folder.
// Part files from anything else are left alone.
func (s *server) removeUnfinished() {
	s.partsMu.Lock()
	defer s.partsMu.Unlock()
	for part := range s.parts {
		s.root.Remove(part)
		delete(s.parts, part)
	}
}

func (s *server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	rel, ok := s.pathParam(w, r, "path")
	if !ok {
		return
	}
	if rel == "." {
		httpError(w, http.StatusBadRequest, "bad folder name")
		return
	}
	if err := s.root.Mkdir(osPath(rel), 0o755); err != nil {
		s.fail(w, err)
		return
	}
	s.logAction(r, "mkdir", rel)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleRename(w http.ResponseWriter, r *http.Request) {
	from, ok := s.pathParam(w, r, "from")
	if !ok {
		return
	}
	to, ok := s.pathParam(w, r, "to")
	if !ok {
		return
	}
	if from == "." || to == "." || strings.HasSuffix(to, partSuffix) {
		httpError(w, http.StatusBadRequest, "bad name")
		return
	}
	if to == from || strings.HasPrefix(to, from+"/") {
		httpError(w, http.StatusBadRequest, "can't move a folder into itself")
		return
	}
	if _, err := s.root.Lstat(osPath(from)); err != nil {
		s.fail(w, err)
		return
	}
	if _, err := s.root.Lstat(osPath(to)); err == nil {
		httpError(w, http.StatusConflict, "exists")
		return
	}
	if err := s.root.Rename(osPath(from), osPath(to)); err != nil {
		s.fail(w, err)
		return
	}
	s.logAction(r, "rename", from+" -> "+to)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleDelete(w http.ResponseWriter, r *http.Request) {
	rel, ok := s.pathParam(w, r, "path")
	if !ok {
		return
	}
	if rel == "." {
		httpError(w, http.StatusBadRequest, "can't delete the shared folder itself")
		return
	}
	if _, err := s.root.Lstat(osPath(rel)); err != nil {
		s.fail(w, err)
		return
	}
	// RemoveAll removes a symlink itself, never what it points to.
	if err := s.root.RemoveAll(osPath(rel)); err != nil {
		s.fail(w, err)
		return
	}
	s.logAction(r, "delete", rel)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
