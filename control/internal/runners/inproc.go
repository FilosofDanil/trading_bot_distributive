package runners

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
)

// NewInProcess drives a runner that lives in the same process (the trader service): requests go straight to its
// http.Handler, with no socket, DNS or private network in between. The handler sees the same headers, token and
// body as over the network, so the runner API (docs/runner_api.md) and every client method stay the same.
func NewInProcess(name string, h http.Handler, token string) *Client {
	return &Client{Name: name, URL: "http://inproc." + name, token: token,
		hc: &http.Client{Transport: handlerTransport{h}}}
}

// handlerTransport is an http.RoundTripper that calls a handler in memory. The handler runs in its own goroutine
// so a request timeout (the client's context) is honoured even when the handler is slow, as over the network.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.RemoteAddr == "" {
		req = req.Clone(req.Context())
		req.RemoteAddr = "inproc"
	}
	rec := &recorder{header: http.Header{}, code: http.StatusOK}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil { // a panicking handler is a 500, as net/http would answer
				rec.code, rec.wrote = http.StatusInternalServerError, true
				rec.body.Reset()
				rec.body.WriteString(`{"error":"runner handler panic"}`)
			}
		}()
		t.h.ServeHTTP(rec, req)
	}()
	select {
	case <-done:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	body := rec.body.Bytes()
	resp := &http.Response{
		Status:        strconv.Itoa(rec.code) + " " + http.StatusText(rec.code),
		StatusCode:    rec.code,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        rec.header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
	return resp, nil
}

// recorder is the minimal http.ResponseWriter the transport needs.
type recorder struct {
	header http.Header
	body   bytes.Buffer
	code   int
	wrote  bool
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(code int) {
	if !r.wrote {
		r.code, r.wrote = code, true
	}
}

func (r *recorder) Write(p []byte) (int, error) {
	r.wrote = true
	return r.body.Write(p)
}
