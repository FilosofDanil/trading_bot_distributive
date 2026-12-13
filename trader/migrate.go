package main

// One-time copy of the old runner volumes. A Railway volume belongs to one service, so the old runner services run
// tools/volexport (a read-only file server on their volume) and trader pulls their files over the private network
// at its first start, before any bot is built. A file that already exists here is never overwritten: identical
// content is skipped, different content is reported as a conflict and the local copy is kept. A source that was
// copied completely leaves a marker (.migrated-<host>), so later starts skip it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type remoteFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type migrateReport struct {
	Copied, Same, Done int
	Bytes              int64
	Conflicts          []string
}

func (r migrateReport) String() string {
	s := fmt.Sprintf("%d file(s) copied (%d KB), %d identical, %d source(s) already done", r.Copied, r.Bytes>>10, r.Same, r.Done)
	if len(r.Conflicts) > 0 {
		s += "; kept the local copy of: " + strings.Join(r.Conflicts, ", ")
	}
	return s
}

var migrateClient = &http.Client{Timeout: 2 * time.Minute}

func migrate(ctx context.Context, sources []string, token, dir string, wait time.Duration) (migrateReport, error) {
	var rep migrateReport
	for _, src := range sources {
		src = strings.TrimRight(strings.TrimSpace(src), "/")
		if src == "" {
			continue
		}
		u, err := url.Parse(src)
		if err != nil || u.Host == "" {
			return rep, fmt.Errorf("MIGRATE_FROM: bad url %q", src)
		}
		marker := filepath.Join(dir, ".migrated-"+strings.NewReplacer(":", "_", "/", "_").Replace(u.Host))
		if _, err := os.Stat(marker); err == nil {
			rep.Done++
			continue
		}
		files, err := listWithRetry(ctx, src, token, wait)
		if err != nil {
			return rep, fmt.Errorf("%s: %w", u.Host, err)
		}
		for _, f := range files {
			dst, err := localPath(dir, f.Name)
			if err != nil {
				return rep, fmt.Errorf("%s: %w", u.Host, err)
			}
			if sum, err := fileSHA(dst); err == nil {
				if sum == f.SHA256 {
					rep.Same++
				} else {
					rep.Conflicts = append(rep.Conflicts, f.Name)
					log.Printf("migrate: %s/%s differs from the local file: local kept", u.Host, f.Name)
				}
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return rep, err
			}
			if err := fetch(ctx, src, token, f, dst); err != nil {
				return rep, fmt.Errorf("%s/%s: %w", u.Host, f.Name, err)
			}
			rep.Copied++
			rep.Bytes += f.Size
			log.Printf("migrate: %s/%s copied (%d bytes)", u.Host, f.Name, f.Size)
		}
		if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// listWithRetry waits for the source to come up (it may be deploying at the same moment).
func listWithRetry(ctx context.Context, src, token string, wait time.Duration) ([]remoteFile, error) {
	deadline := time.Now().Add(wait)
	for {
		files, err := list(ctx, src, token)
		if err == nil {
			return files, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		log.Printf("migrate: %s not ready (%v), retrying", src, err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

func get(ctx context.Context, rawURL, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Control-Token", token)
	resp, err := migrateClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return resp, nil
}

func list(ctx context.Context, src, token string) ([]remoteFile, error) {
	resp, err := get(ctx, src+"/files", token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var files []remoteFile
	if err := json.NewDecoder(resp.Body).Decode(&files); err != nil {
		return nil, fmt.Errorf("decode /files: %w", err)
	}
	return files, nil
}

// fetch streams one file to dst.tmp, checks its sha256, then renames it into place.
func fetch(ctx context.Context, src, token string, f remoteFile, dst string) error {
	resp, err := get(ctx, src+"/file?name="+url.QueryEscape(f.Name), token)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), resp.Body)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		err = fmt.Errorf("sha256 mismatch (%d bytes received)", n)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// localPath maps a remote name into dir and refuses anything that would leave it.
func localPath(dir, name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return "", fmt.Errorf("refused file name %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." || part == "" {
			return "", fmt.Errorf("refused file name %q", name)
		}
	}
	return filepath.Join(dir, filepath.FromSlash(name)), nil
}

func fileSHA(path string) (string, error) {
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
