package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Child runs a bot of a kind whose code keeps its settings in package globals (density_bounce, funding_carry) as a
// child process of the same binary: `<exe> child <Arg>`. The child serves the runner API on a loopback port it
// prints as "ADDR host:port"; it exits when its stdin closes (the parent died) or on SIGTERM/SIGINT.
type Child struct {
	Arg     string // "density" | "carry"
	InnerID string // the strategy id the child reports ("bounce.density")
	// Env builds the child's environment (on top of a minimal base: PATH, HOME, TZ, certificates).
	Env func(s Spec, dir string) ([]string, error)
}

// StartChild is a Kind.Start for a child process kind.
func StartChild(c Child) func(ctx context.Context, env Env) (Instance, error) {
	return func(ctx context.Context, env Env) (Instance, error) {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		extra, err := c.Env(env.Spec, env.Dir)
		if err != nil {
			return nil, err
		}
		token := randToken()
		cmd := exec.Command(exe, "child", c.Arg)
		cmd.Env = append(baseEnv(), extra...)
		cmd.Env = append(cmd.Env, "CONTROL_TOKEN="+token, "ENGINE_BOT="+env.Spec.Name)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		name := env.Spec.Name
		go pipeLog(name, stderr)
		addr := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(stdout)
			for sc.Scan() {
				l := sc.Text()
				if a, ok := strings.CutPrefix(l, "ADDR "); ok {
					select {
					case addr <- strings.TrimSpace(a):
					default:
					}
					continue
				}
				log.Printf("[%s] %s", name, l)
			}
		}()
		exited := make(chan error, 1)
		go func() { exited <- cmd.Wait() }()
		var a string
		select {
		case a = <-addr:
		case err := <-exited:
			return nil, fmt.Errorf("child exited at start: %v", err)
		case <-time.After(90 * time.Second):
			_ = cmd.Process.Kill()
			return nil, errors.New("child did not report its address in 90 s")
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return nil, ctx.Err()
		}
		p := &childProc{name: name, inner: c.InnerID, base: "http://" + a, token: token, seqBase: SeqBase(env.Spec.Rev),
			cmd: cmd, stdin: stdin, exited: exited, http: &http.Client{Timeout: 30 * time.Second}}
		return p, nil
	}
}

func randToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// baseEnv is the part of the parent's environment a child may see (no secrets, no other bot's settings).
func baseEnv() []string {
	var out []string
	for _, k := range []string{"PATH", "HOME", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTPS_PROXY", "HTTP_PROXY",
		"NO_PROXY", "SYSTEMROOT", "TEMP", "TMP"} {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func pipeLog(name string, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		log.Printf("[%s] %s", name, sc.Text())
	}
}

type childProc struct {
	name, inner, base, token string
	seqBase                  int64
	cmd                      *exec.Cmd
	stdin                    io.WriteCloser
	exited                   chan error
	http                     *http.Client
}

// Run waits for ctx (then stops the child gracefully) or for the child to exit on its own (an error: restart).
func (p *childProc) Run(ctx context.Context) error {
	select {
	case err := <-p.exited:
		return fmt.Errorf("child process exited: %v", err)
	case <-ctx.Done():
	}
	_ = p.stdin.Close() // the child treats EOF on stdin as a stop
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.exited:
	case <-time.After(25 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.exited
	}
	return nil
}

// Handler proxies the runner API: the bot's name outside, the child's own id inside; event numbers are shifted by
// the revision so they keep growing when a bot is edited.
func (p *childProc) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		parts := strings.Split(strings.Trim(path, "/"), "/")
		op := ""
		if len(parts) >= 4 {
			parts[2] = p.inner
			op = parts[3]
			path = "/" + strings.Join(parts, "/")
		}
		q := r.URL.Query()
		if op == "events" {
			if s := q.Get("since"); s != "" {
				since, _ := strconv.ParseInt(s, 10, 64)
				switch {
				case since >= p.seqBase:
					since -= p.seqBase
				case since >= 0:
					since = 0
				}
				q.Set("since", strconv.FormatInt(since, 10))
			}
		}
		u := p.base + path
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, u, r.Body)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Control-Token", p.token)
		resp, err := p.http.Do(req)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": "child: " + err.Error()})
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if resp.StatusCode == 200 {
			body = p.rewrite(op, len(parts) == 2 && parts[1] == "strategies", body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
	})
}

func (p *childProc) rewrite(op string, list bool, body []byte) []byte {
	fix := func(m map[string]any) {
		if m == nil {
			return
		}
		if id, ok := m["id"].(string); ok && id == p.inner {
			m["id"] = p.name
		}
	}
	switch {
	case list:
		var l []map[string]any
		if json.Unmarshal(body, &l) != nil {
			return body
		}
		for _, m := range l {
			fix(m)
		}
		out, _ := json.Marshal(l)
		return out
	case op == "pause" || op == "resume":
		var m map[string]any
		if json.Unmarshal(body, &m) != nil {
			return body
		}
		if s, ok := m["strategy"].(map[string]any); ok {
			fix(s)
		}
		out, _ := json.Marshal(m)
		return out
	case op == "events":
		var l []map[string]any
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if dec.Decode(&l) != nil {
			return body
		}
		for _, m := range l {
			if n, ok := m["seq"].(json.Number); ok {
				v, _ := n.Int64()
				m["seq"] = v + p.seqBase
			}
		}
		out, _ := json.Marshal(l)
		return out
	}
	return body
}

// ServeChild is the child side: serve h on a loopback port, print it, stop on stdin EOF or a signal.
func ServeChild(ctx context.Context, h http.Handler, run func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // the parent closes stdin to stop us; it also closes when the parent dies
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	ln, err := listenLoopback()
	if err != nil {
		return err
	}
	go func() { _ = srv.Serve(ln) }()
	fmt.Printf("ADDR %s\n", ln.Addr())
	err = run(ctx)
	sctx, c2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer c2()
	_ = srv.Shutdown(sctx)
	return err
}

func listenLoopback() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
