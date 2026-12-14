package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const testToken = "test-token-0123456789"

type fixture struct {
	t       *testing.T
	dir     string // the shared folder
	outside string // a folder next to it that must stay unreachable
	srv     *server
	symlink bool // whether an escaping symlink could be made
}

// newFixture shares dir/share, holding a.txt, sub/b.txt, sub/deep/c.txt and,
// where the OS allows, escape -> ../outside and escape.txt -> ../outside/secret.txt.
func newFixture(t *testing.T, write bool) *fixture {
	t.Helper()
	base := t.TempDir()
	f := &fixture{t: t, dir: filepath.Join(base, "share"), outside: filepath.Join(base, "outside")}
	must(t, os.MkdirAll(filepath.Join(f.dir, "sub", "deep"), 0o755))
	must(t, os.MkdirAll(f.outside, 0o755))
	must(t, os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("hello"), 0o644))
	must(t, os.WriteFile(filepath.Join(f.dir, "sub", "b.txt"), []byte("bee"), 0o644))
	must(t, os.WriteFile(filepath.Join(f.dir, "sub", "deep", "c.txt"), []byte("sea"), 0o644))
	must(t, os.WriteFile(filepath.Join(f.outside, "secret.txt"), []byte("SECRET"), 0o644))
	if os.Symlink(f.outside, filepath.Join(f.dir, "escape")) == nil &&
		os.Symlink(filepath.Join(f.outside, "secret.txt"), filepath.Join(f.dir, "escape.txt")) == nil {
		f.symlink = true
	}
	root, err := os.OpenRoot(f.dir)
	must(t, err)
	t.Cleanup(func() { root.Close() })
	f.srv = newServer(root, "share", testToken, write, false, t.Logf)
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// do sends a request with the session cookie and the X-Scopy header.
func (f *fixture) do(method, target string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	req.AddCookie(&http.Cookie{Name: f.srv.cookie, Value: testToken})
	req.Header.Set("X-Scopy", "1")
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, req)
	return w
}

func (f *fixture) list(p string) []string {
	f.t.Helper()
	w := f.do("GET", "/api/list?path="+url.QueryEscape(p), nil)
	if w.Code != 200 {
		f.t.Fatalf("list %q: %d %s", p, w.Code, w.Body)
	}
	var res struct{ Entries []entry }
	must(f.t, json.Unmarshal(w.Body.Bytes(), &res))
	var names []string
	for _, e := range res.Entries {
		names = append(names, e.Name)
	}
	return names
}

func TestCleanPath(t *testing.T) {
	good := map[string]string{
		"": ".", "/": ".", ".": ".", "a": "a", "/a/b/": "a/b", "a//b": "a/b", "./a/./b": "a/b", "a b/c": "a b/c",
	}
	for in, want := range good {
		if got, err := cleanPath(in); err != nil || got != want {
			t.Errorf("cleanPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"..", "../x", "a/../../x", "a/..", "/../etc", "a\x00b"}
	if runtime.GOOS == "windows" {
		bad = append(bad, `..\x`, `a\..\..\x`, `C:\Windows`, "C:/Windows", "a.txt:stream")
	}
	for _, in := range bad {
		if got, err := cleanPath(in); err == nil {
			t.Errorf("cleanPath(%q) = %q, want an error", in, got)
		}
	}
}

func TestAuth(t *testing.T) {
	f := newFixture(t, false)
	send := func(target string, mod func(*http.Request)) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", target, nil)
		if mod != nil {
			mod(req)
		}
		w := httptest.NewRecorder()
		f.srv.ServeHTTP(w, req)
		return w
	}
	if w := send("/healthz", nil); w.Code != 200 {
		t.Errorf("healthz without key: %d", w.Code)
	}
	for _, target := range []string{"/", "/api/info", "/api/list?path=", "/dl?path=a.txt", "/zip?path=", "/?key=wrong", "/dl?path=a.txt&key=wrong"} {
		if w := send(target, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without valid key: %d, want 401", target, w.Code)
		}
	}
	if w := send("/api/info", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: f.srv.cookie, Value: "wrong"}) }); w.Code != 401 {
		t.Errorf("wrong cookie: %d", w.Code)
	}

	w := send("/?key="+testToken, nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("key link: %d to %q, want 303 to /", w.Code, w.Header().Get("Location"))
	}
	c := w.Result().Cookies()
	if len(c) != 1 || c[0].Value != testToken || !c[0].HttpOnly || c[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("key link cookie: %+v", c)
	}
	if w := send("/api/info", func(r *http.Request) { r.AddCookie(c[0]) }); w.Code != 200 {
		t.Errorf("with cookie: %d", w.Code)
	}
	if w := send("/api/info", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testToken) }); w.Code != 200 {
		t.Errorf("with bearer: %d", w.Code)
	}
	if w := send("/dl?path=a.txt&key="+testToken, nil); w.Code != 200 || w.Body.String() != "hello" {
		t.Errorf("download with key: %d %q", w.Code, w.Body)
	}
}

func TestReadOnlyRefusesChanges(t *testing.T) {
	f := newFixture(t, false)
	for _, r := range [][2]string{
		{"PUT", "/api/upload?path=n.txt&offset=0&size=1&final=1"},
		{"POST", "/api/mkdir?path=new"},
		{"POST", "/api/rename?from=a.txt&to=z.txt"},
		{"DELETE", "/api/delete?path=a.txt"},
	} {
		if w := f.do(r[0], r[1], []byte("x")); w.Code != http.StatusForbidden {
			t.Errorf("%s %s read-only: %d, want 403", r[0], r[1], w.Code)
		}
	}
	if _, err := os.Stat(filepath.Join(f.dir, "a.txt")); err != nil {
		t.Error("a.txt changed in read-only mode")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "new")); err == nil {
		t.Error("mkdir worked in read-only mode")
	}
}

func TestChangesNeedHeader(t *testing.T) {
	f := newFixture(t, true)
	req := httptest.NewRequest("DELETE", "/api/delete?path=a.txt", nil)
	req.AddCookie(&http.Cookie{Name: f.srv.cookie, Value: testToken})
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("delete without X-Scopy: %d, want 403", w.Code)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "a.txt")); err != nil {
		t.Error("a.txt was deleted without X-Scopy")
	}
}

func TestCannotEscape(t *testing.T) {
	f := newFixture(t, true)
	rel, _ := filepath.Rel(f.dir, filepath.Join(f.outside, "secret.txt"))
	targets := []string{
		"/dl?path=" + url.QueryEscape(filepath.ToSlash(rel)),
		"/dl?path=" + url.QueryEscape(filepath.Join(f.outside, "secret.txt")),
		"/dl?path=..%2Foutside%2Fsecret.txt",
		"/dl?path=sub%2F..%2F..%2Foutside%2Fsecret.txt",
		"/api/list?path=..",
		"/zip?path=..",
		"/dl?path=escape.txt",
		"/dl?path=escape%2Fsecret.txt",
		"/api/list?path=escape",
		"/zip?path=escape",
	}
	if runtime.GOOS == "windows" {
		targets = append(targets, "/dl?path="+url.QueryEscape(`..\outside\secret.txt`))
	}
	for _, target := range targets {
		w := f.do("GET", target, nil)
		if w.Code == 200 || strings.Contains(w.Body.String(), "SECRET") {
			t.Errorf("GET %s: %d %q; must not reach outside", target, w.Code, w.Body)
		}
	}
	changes := [][2]string{
		{"POST", "/api/mkdir?path=..%2Fmade"},
		{"POST", "/api/mkdir?path=escape%2Fmade"},
		{"PUT", "/api/upload?path=..%2Fput.txt&offset=0&size=1&final=1"},
		{"PUT", "/api/upload?path=escape%2Fput.txt&offset=0&size=1&final=1"},
		{"POST", "/api/rename?from=a.txt&to=..%2Fmoved.txt"},
		{"POST", "/api/rename?from=a.txt&to=escape%2Fmoved.txt"},
		{"DELETE", "/api/delete?path=..%2Foutside%2Fsecret.txt"},
		{"DELETE", "/api/delete?path=escape%2Fsecret.txt"},
		{"DELETE", "/api/delete?path="},
		{"DELETE", "/api/delete?path=%2F"},
	}
	for _, c := range changes {
		if w := f.do(c[0], c[1], []byte("x")); w.Code < 400 {
			t.Errorf("%s %s: %d, want refusal", c[0], c[1], w.Code)
		}
	}
	for _, name := range []string{"made", "put.txt", "moved.txt"} {
		if _, err := os.Stat(filepath.Join(f.outside, name)); err == nil {
			t.Errorf("%s was created outside the shared folder", name)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(f.dir), name)); err == nil {
			t.Errorf("%s was created next to the shared folder", name)
		}
	}
	if b, err := os.ReadFile(filepath.Join(f.outside, "secret.txt")); err != nil || string(b) != "SECRET" {
		t.Error("secret.txt outside was changed or deleted")
	}
	if _, err := os.Stat(f.dir); err != nil {
		t.Error("the shared folder itself was deleted")
	}
}

func TestEscapingSymlinksAreHidden(t *testing.T) {
	f := newFixture(t, true)
	if !f.symlink {
		t.Skip("can't create symlinks here")
	}
	got := f.list("")
	want := []string{"sub", "a.txt"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("list = %v, want %v (escaping links left out)", got, want)
	}
	names := zipNames(t, f.do("GET", "/zip?path=", nil))
	for _, n := range names {
		if strings.Contains(n, "escape") || strings.Contains(n, "secret") {
			t.Errorf("zip contains %s", n)
		}
	}
	// Deleting the link removes the link, not what it points to.
	if w := f.do("DELETE", "/api/delete?path=escape", nil); w.Code != 200 {
		t.Fatalf("delete link: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(f.outside, "secret.txt")); err != nil {
		t.Error("deleting the link deleted the folder it points to")
	}
}

func TestListAndDownload(t *testing.T) {
	f := newFixture(t, false)
	if got := f.list("sub"); strings.Join(got, ",") != "deep,b.txt" {
		t.Errorf("list sub = %v", got)
	}
	w := f.do("GET", "/dl?path=sub%2Fb.txt", nil)
	if w.Code != 200 || w.Body.String() != "bee" {
		t.Fatalf("download: %d %q", w.Code, w.Body)
	}
	h := w.Header()
	if h.Get("Content-Security-Policy") != "sandbox" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") ||
		h.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("download headers: %v", h)
	}

	// Range requests work, for resuming and for video.
	req := httptest.NewRequest("GET", "/dl?path=a.txt", nil)
	req.AddCookie(&http.Cookie{Name: f.srv.cookie, Value: testToken})
	req.Header.Set("Range", "bytes=1-3")
	rw := httptest.NewRecorder()
	f.srv.ServeHTTP(rw, req)
	if rw.Code != http.StatusPartialContent || rw.Body.String() != "ell" {
		t.Errorf("range: %d %q", rw.Code, rw.Body)
	}

	// HTML shown in place is plain text in a sandbox.
	must(t, os.WriteFile(filepath.Join(f.dir, "x.html"), []byte("<script>alert(1)</script>"), 0o644))
	w = f.do("GET", "/dl?path=x.html&inline=1", nil)
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" || w.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Errorf("inline html: type %q csp %q", ct, w.Header().Get("Content-Security-Policy"))
	}
	w = f.do("GET", "/dl?path=sub", nil)
	if w.Code != http.StatusBadRequest {
		t.Errorf("download a folder: %d, want 400", w.Code)
	}
	if w := f.do("GET", "/dl?path=nope.txt", nil); w.Code != http.StatusNotFound {
		t.Errorf("missing file: %d, want 404", w.Code)
	}
}

func zipNames(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	if w.Code != 200 {
		t.Fatalf("zip: %d %s", w.Code, w.Body)
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	must(t, err)
	var names []string
	for _, zf := range zr.File {
		names = append(names, zf.Name)
	}
	sort.Strings(names)
	return names
}

func TestZip(t *testing.T) {
	f := newFixture(t, false)
	must(t, os.WriteFile(filepath.Join(f.dir, "half.bin"+partSuffix), []byte("partial"), 0o644))
	got := strings.Join(zipNames(t, f.do("GET", "/zip?path=", nil)), ",")
	want := "share/,share/a.txt,share/sub/,share/sub/b.txt,share/sub/deep/,share/sub/deep/c.txt"
	if got != want {
		t.Errorf("zip of root:\n got %s\nwant %s", got, want)
	}
	got = strings.Join(zipNames(t, f.do("GET", "/zip?path=sub", nil)), ",")
	if want := "sub/,sub/b.txt,sub/deep/,sub/deep/c.txt"; got != want {
		t.Errorf("zip of sub:\n got %s\nwant %s", got, want)
	}
}

func TestChunkedUpload(t *testing.T) {
	f := newFixture(t, true)
	data := bytes.Repeat([]byte("0123456789"), 10) // 100 bytes in chunks of 40
	up := func(p string, off int, chunk []byte, extra string) *httptest.ResponseRecorder {
		return f.do("PUT", "/api/upload?path="+url.QueryEscape(p)+"&size=100&offset="+itoa(off)+extra, chunk)
	}
	if w := up("new/dir/file.bin", 0, data[:40], ""); w.Code != 200 {
		t.Fatalf("chunk 1: %d %s", w.Code, w.Body)
	}
	// The wrong offset is refused and the server says where it is.
	w := up("new/dir/file.bin", 80, data[80:], "&final=1")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"size":40`) {
		t.Fatalf("wrong offset: %d %s", w.Code, w.Body)
	}
	if w := up("new/dir/file.bin", 40, data[40:80], ""); w.Code != 200 {
		t.Fatalf("chunk 2: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "new", "dir", "file.bin")); err == nil {
		t.Fatal("file appeared before the last chunk")
	}
	if got := f.list("new/dir"); len(got) != 0 {
		t.Errorf("part file is listed: %v", got)
	}
	if w := up("new/dir/file.bin", 80, data[80:], "&final=1"); w.Code != 200 {
		t.Fatalf("chunk 3: %d %s", w.Code, w.Body)
	}
	got, err := os.ReadFile(filepath.Join(f.dir, "new", "dir", "file.bin"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("uploaded file = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "new", "dir", "file.bin"+partSuffix)); err == nil {
		t.Error("part file left behind")
	}

	// An upload that is started and abandoned is cleaned up on exit; a part
	// file this run didn't make is left alone.
	if w := up("abandoned.bin", 0, data[:40], ""); w.Code != 200 {
		t.Fatalf("abandoned chunk: %d", w.Code)
	}
	must(t, os.WriteFile(filepath.Join(f.dir, "other.bin"+partSuffix), []byte("x"), 0o644))
	f.srv.removeUnfinished()
	if _, err := os.Stat(filepath.Join(f.dir, "abandoned.bin"+partSuffix)); err == nil {
		t.Error("abandoned part file not removed")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "other.bin"+partSuffix)); err != nil {
		t.Error("removed a part file this run didn't make")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "new", "dir", "file.bin")); err != nil {
		t.Error("cleanup removed a finished upload")
	}

	// A final chunk that comes up short doesn't produce a file.
	if w := up("short.bin", 0, data[:60], "&final=1"); w.Code != http.StatusConflict {
		t.Errorf("short upload: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "short.bin")); err == nil {
		t.Error("short upload produced a file")
	}

	// Existing files need overwrite=1.
	one := func(p, body, extra string) *httptest.ResponseRecorder {
		return f.do("PUT", "/api/upload?path="+p+"&offset=0&size="+itoa(len(body))+"&final=1"+extra, []byte(body))
	}
	if w := one("a.txt", "new", ""); w.Code != http.StatusConflict {
		t.Errorf("overwrite without flag: %d", w.Code)
	}
	if b, _ := os.ReadFile(filepath.Join(f.dir, "a.txt")); string(b) != "hello" {
		t.Errorf("a.txt changed without overwrite: %q", b)
	}
	if w := one("a.txt", "new", "&overwrite=1"); w.Code != 200 {
		t.Errorf("overwrite: %d %s", w.Code, w.Body)
	}
	if b, _ := os.ReadFile(filepath.Join(f.dir, "a.txt")); string(b) != "new" {
		t.Errorf("a.txt after overwrite: %q", b)
	}
	if w := one("sub", "x", "&overwrite=1"); w.Code != http.StatusConflict {
		t.Errorf("overwrite a folder: %d, want 409", w.Code)
	}
	if w := one("empty.txt", "", ""); w.Code != 200 {
		t.Errorf("empty file: %d %s", w.Code, w.Body)
	}
	if fi, err := os.Stat(filepath.Join(f.dir, "empty.txt")); err != nil || fi.Size() != 0 {
		t.Errorf("empty file: %v %v", fi, err)
	}
}

func TestMkdirRenameDelete(t *testing.T) {
	f := newFixture(t, true)
	if w := f.do("POST", "/api/mkdir?path=fresh", nil); w.Code != 200 {
		t.Errorf("mkdir: %d", w.Code)
	}
	if w := f.do("POST", "/api/mkdir?path=fresh", nil); w.Code != http.StatusConflict {
		t.Errorf("mkdir twice: %d, want 409", w.Code)
	}
	if w := f.do("POST", "/api/rename?from=a.txt&to=fresh%2Fa2.txt", nil); w.Code != 200 {
		t.Errorf("rename: %d %s", w.Code, w.Body)
	}
	if b, err := os.ReadFile(filepath.Join(f.dir, "fresh", "a2.txt")); err != nil || string(b) != "hello" {
		t.Errorf("renamed file: %q %v", b, err)
	}
	if w := f.do("POST", "/api/rename?from=sub&to=sub%2Fdeep%2Fsub", nil); w.Code != http.StatusBadRequest {
		t.Errorf("move folder into itself: %d, want 400", w.Code)
	}
	if w := f.do("POST", "/api/rename?from=fresh%2Fa2.txt&to=sub%2Fb.txt", nil); w.Code != http.StatusConflict {
		t.Errorf("rename onto existing: %d, want 409", w.Code)
	}
	if w := f.do("DELETE", "/api/delete?path=sub", nil); w.Code != 200 {
		t.Errorf("delete folder: %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "sub")); err == nil {
		t.Error("sub still there")
	}
	if w := f.do("DELETE", "/api/delete?path=sub", nil); w.Code != http.StatusNotFound {
		t.Errorf("delete missing: %d, want 404", w.Code)
	}
}

func TestParseArgs(t *testing.T) {
	cases := []struct {
		args   []string
		folder string
		write  bool
		err    bool
	}{
		{nil, "", false, false},
		{[]string{"x"}, "x", false, false},
		{[]string{"x", "--write"}, "x", true, false},
		{[]string{"--write", "x"}, "x", true, false},
		{[]string{"-w", "x", "--lan"}, "x", true, false},
		{[]string{"x", "y"}, "", false, true},
		{[]string{"--nope"}, "", false, true},
		{[]string{"--port", "70000", "x"}, "", false, true},
	}
	for _, c := range cases {
		o, err := parseArgs(c.args)
		if (err != nil) != c.err || (!c.err && (o.folder != c.folder || o.write != c.write)) {
			t.Errorf("parseArgs(%q) = %+v, %v", c.args, o, err)
		}
	}
}

func TestAskFolder(t *testing.T) {
	dir := t.TempDir()
	home, _ := os.UserHomeDir()
	var o options
	// A missing folder is asked again; quotes are stripped; then yes to writing.
	in := bufio.NewReader(strings.NewReader("/no/such/folder\n\"" + dir + "\"\ny\n"))
	got, err := askFolder(&o, in, io.Discard)
	if err != nil || got != dir || !o.write {
		t.Errorf("askFolder = %q, %v, write=%v", got, err, o.write)
	}
	// The home folder needs a yes; "n" goes back to the folder question,
	// and running out of input stops.
	o = options{}
	in = bufio.NewReader(strings.NewReader(home + "\nn\n"))
	if got, err := askFolder(&o, in, io.Discard); err == nil {
		t.Errorf("home folder without yes: %q", got)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
