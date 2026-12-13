package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type fileInfo struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Sha256 string `json:"sha256"`
	Mtime  string `json:"mtime"`
}

type server struct {
	token string
	dir   string
	mux   *http.ServeMux
}

func newServer(token, dir string) http.Handler {
	s := &server{token: token, dir: dir, mux: http.NewServeMux()}
	s.mux.HandleFunc("/healthz", s.healthz)
	s.mux.HandleFunc("/files", s.guard(s.list))
	s.mux.HandleFunc("/file", s.guard(s.file))
	return s.mux
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(c int) {
	w.status = c
	w.ResponseWriter.WriteHeader(c)
}

func logReq(r *http.Request, name string, size int64, status int) {
	log.Printf("method=%s path=%s name=%q size=%d status=%d", r.Method, r.URL.Path, name, size, status)
}

func (s *server) healthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok")
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	b, _ := json.Marshal(map[string]string{"error": msg})
	_, _ = w.Write(b)
}

func (s *server) guard(h func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			logReq(r, "", 0, http.StatusMethodNotAllowed)
			return
		}
		if s.token == "" {
			writeErr(w, http.StatusServiceUnavailable, "service not configured")
			logReq(r, "", 0, http.StatusServiceUnavailable)
			return
		}
		got := r.Header.Get("X-Control-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			logReq(r, "", 0, http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	out := []fileInfo{}
	err := filepath.WalkDir(s.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "lost+found" && p != s.dir {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // symlinks, devices, etc.
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum, err := hashFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(s.dir, p)
		if err != nil {
			return err
		}
		out = append(out, fileInfo{
			Name:   filepath.ToSlash(rel),
			Size:   info.Size(),
			Sha256: sum,
			Mtime:  info.ModTime().UTC().Format(time.RFC3339),
		})
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "list failed")
		logReq(r, "", 0, http.StatusInternalServerError)
		return
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(out)
	logReq(r, "", int64(len(out)), http.StatusOK)
}

func validName(name string) bool {
	if name == "" || strings.ContainsRune(name, 0) {
		return false
	}
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) || filepath.IsAbs(name) || filepath.VolumeName(name) != "" {
		return false
	}
	for _, el := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		if el == ".." {
			return false
		}
	}
	return true
}

func (s *server) file(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !validName(name) {
		writeErr(w, http.StatusBadRequest, "bad name")
		logReq(r, name, 0, http.StatusBadRequest)
		return
	}
	full := filepath.Join(s.dir, filepath.FromSlash(name))
	rel, err := filepath.Rel(s.dir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		writeErr(w, http.StatusBadRequest, "bad name")
		logReq(r, name, 0, http.StatusBadRequest)
		return
	}
	fi, err := os.Lstat(full)
	if err != nil || !fi.Mode().IsRegular() {
		writeErr(w, http.StatusNotFound, "not found")
		logReq(r, name, 0, http.StatusNotFound)
		return
	}
	sum, err := hashFile(full)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		logReq(r, name, 0, http.StatusNotFound)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		logReq(r, name, 0, http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.Header().Set("X-Sha256", sum)
	w.WriteHeader(http.StatusOK)
	_, _ = io.CopyN(w, f, fi.Size())
	logReq(r, name, fi.Size(), http.StatusOK)
}
