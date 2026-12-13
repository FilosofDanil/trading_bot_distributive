package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

const tok = "secret"

func get(t *testing.T, h http.Handler, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("X-Control-Token", token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func setup(t *testing.T) (string, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "lost+found"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"b.json":            "hello",
		"sub/a.db":          "world!!",
		"sub/deep/c.txt":    "",
		"lost+found/skipme": "x",
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(n)), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, newServer(tok, dir)
}

func TestList(t *testing.T) {
	dir, h := setup(t)
	rec := get(t, h, "/files", tok)
	if rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
	var got []fileInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"b.json": "hello", "sub/a.db": "world!!", "sub/deep/c.txt": ""}
	if len(got) != len(want) {
		t.Fatalf("got %d entries: %+v", len(got), got)
	}
	for i, g := range got {
		c, ok := want[g.Name]
		if !ok {
			t.Fatalf("unexpected %q", g.Name)
		}
		if g.Size != int64(len(c)) || g.Sha256 != sum([]byte(c)) || g.Mtime == "" {
			t.Errorf("bad entry %+v", g)
		}
		if i > 0 && got[i-1].Name >= g.Name {
			t.Errorf("not sorted")
		}
	}

	t.Run("symlink", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(dir, "b.json"), filepath.Join(dir, "link")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		var l []fileInfo
		_ = json.Unmarshal(get(t, h, "/files", tok).Body.Bytes(), &l)
		for _, e := range l {
			if e.Name == "link" {
				t.Fatal("symlink listed")
			}
		}
		if len(l) != 3 {
			t.Fatalf("got %d", len(l))
		}
	})
}

func TestFileStream(t *testing.T) {
	_, h := setup(t)
	rec := get(t, h, "/file?name="+url.QueryEscape("sub/a.db"), tok)
	if rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
	b, _ := io.ReadAll(rec.Body)
	if string(b) != "world!!" {
		t.Fatalf("body %q", b)
	}
	if rec.Header().Get("X-Sha256") != sum(b) {
		t.Error("bad X-Sha256")
	}
	if rec.Header().Get("Content-Type") != "application/octet-stream" || rec.Header().Get("Content-Length") != "7" {
		t.Error("bad headers")
	}
}

func TestTraversal(t *testing.T) {
	_, h := setup(t)
	for _, n := range []string{"../x", "/etc/passwd", "a/../../b", ""} {
		if rec := get(t, h, "/file?name="+url.QueryEscape(n), tok); rec.Code != 400 {
			t.Errorf("%q: code %d", n, rec.Code)
		}
	}
}

func TestMissingAndDir(t *testing.T) {
	_, h := setup(t)
	for _, n := range []string{"nope", "sub"} {
		if rec := get(t, h, "/file?name="+n, tok); rec.Code != 404 {
			t.Errorf("%q: code %d", n, rec.Code)
		}
	}
}

func TestAuth(t *testing.T) {
	_, h := setup(t)
	for _, p := range []string{"/files", "/file?name=b.json"} {
		for _, tk := range []string{"", "wrong"} {
			rec := get(t, h, p, tk)
			if rec.Code != 401 {
				t.Errorf("%s %q: code %d", p, tk, rec.Code)
			}
		}
	}
	rec := get(t, h, "/files", "")
	if rec.Body.String() != "{\"error\":\"unauthorized\"}" {
		t.Errorf("body %q", rec.Body.String())
	}
}

func TestEmptyToken(t *testing.T) {
	h := newServer("", t.TempDir())
	if rec := get(t, h, "/files", ""); rec.Code != 503 {
		t.Errorf("files: %d", rec.Code)
	}
	if rec := get(t, h, "/file?name=x", "anything"); rec.Code != 503 {
		t.Errorf("file: %d", rec.Code)
	}
	if rec := get(t, h, "/healthz", ""); rec.Code != 200 {
		t.Errorf("healthz: %d", rec.Code)
	}
}

func TestHealthz(t *testing.T) {
	_, h := setup(t)
	rec := get(t, h, "/healthz", "")
	if rec.Code != 200 || rec.Body.String() != "ok" {
		t.Errorf("%d %q", rec.Code, rec.Body.String())
	}
}
