package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"path"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/fleet"
	"github.com/coder/websocket"
)

// A task lives at an address: "" is this FrIDE, "studio" a computer of the
// fleet, "@work" the bucket work of this FrIDE. The @ keeps the two apart; no
// computer's name can hold one (fleet.CleanName). "studio@work", a bucket of
// another computer, is reserved and refused for now.
//
// The API names an address wherever it used to name a computer
// (/api/node/<address>/…, ?node=<address>), so the UI and the CLI treat a
// task the same way wherever it is.

// bucketAt is the address of a bucket: "" for Default, which is here.
func bucketAt(id string) string {
	if id == "" || id == bucket.Default {
		return ""
	}
	return "@" + id
}

// remote is another FrIDE that this server passes requests on to: a computer
// of the fleet, or the engine of a bucket.
type remote struct {
	name string // as messages name it
	addr string
	key  string // what an engine wants to see, "" for a computer
	// bucket is set for an engine. What it answers is never trusted: agents
	// that may have read anything run behind it.
	bucket string

	client  *http.Client // JSON calls, short timeout
	stream  *http.Client // archives and proxied requests, no overall timeout
	patient *http.Client // aborts, which may have to wait out a finish
}

var errNoFleet = errors.New("this computer is not part of a fleet")

// isSelf reports whether an address is this server itself.
func (s *Server) isSelf(at string) bool {
	return at == "" || at == "_self" || at == "@"+bucket.Default || at == s.selfName()
}

// remote resolves an address other than this server's own.
func (s *Server) remote(at string) (remote, error) {
	node, id, inBucket := strings.Cut(at, "@")
	switch {
	case !inBucket:
		if s.fleet == nil {
			return remote{}, errNoFleet
		}
		p, err := s.fleet.peer(node)
		if err != nil {
			return remote{}, err
		}
		return s.fleet.remote(p), nil
	case node != "" && node != s.selfName():
		return remote{}, fmt.Errorf("%s: buckets of another computer cannot be used from here yet", at)
	default:
		return s.bucketRemote(id)
	}
}

// mark puts the remote's key, and nobody else's, on a request to it.
func (r remote) mark(h http.Header) {
	h.Del("Authorization")
	if r.key != "" {
		h.Set("Authorization", "Bearer "+r.key)
	}
}

func (r remote) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+r.addr+path, body)
	if err != nil {
		return nil, err
	}
	req.Host = fleet.Host
	r.mark(req.Header)
	return req, nil
}

// call does a JSON request against the remote.
func (r remote) call(method, path string, in, out any) error {
	return r.callWith(r.client, method, path, in, out)
}

// callWith is call with a client of the caller's choosing (stream has no timeout).
func (r remote) callWith(c *http.Client, method, path string, in, out any) error {
	return r.callCtx(context.Background(), c, method, path, in, out)
}

func (r remote) callCtx(ctx context.Context, c *http.Client, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := r.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", r.name, err)
	}
	defer resp.Body.Close()
	return r.decode(resp, out)
}

// decode reads an answer of the remote, an engine's only up to a limit.
func (r remote) decode(resp *http.Response, out any) error {
	if r.bucket != "" {
		resp.Body = io.NopCloser(io.LimitReader(resp.Body, maxEngineAnswer))
	}
	return decodeResponse(r.name, resp, out)
}

// maxEngineAnswer bounds what this server reads into its own memory of an
// engine's answer. A proxied answer is passed on without being held.
const maxEngineAnswer = 8 << 20

// abortImport asks the target to drop an incoming task. The target answers once
// a finish running for the slug is done, which can outlast r.client, and the
// source must not restore before it knows the outcome. A target that does not
// answer a trivial request is unreachable: no use waiting out the deadline.
func (r remote) abortImport(slug string, out any) error {
	if err := r.call("GET", "/fleet/info", nil, nil); err != nil {
		return err
	}
	return r.callWith(r.patient, "POST", "/fleet/import/abort", map[string]string{"slug": slug}, out)
}

// abortKept asks the target to drop an incoming task, and reports whether it
// refused because the task is already registered there.
func (r remote) abortKept(slug string) bool {
	var ab struct {
		Status string `json:"status"`
	}
	return r.abortImport(slug, &ab) == nil && strings.HasPrefix(ab.Status, "kept")
}

// target is the remote as the tunnels reach it. at is its address, which is
// what a mirror is listed and closed by.
func (r remote) target(at string) fleet.Target {
	t := fleet.Target{Node: at, Addr: r.addr, Key: r.key}
	if tr, ok := r.stream.Transport.(*http.Transport); ok {
		t.Dial = tr.DialContext
	}
	return t
}

// proxy passes a browser's request on to path of the remote.
func (r remote) proxy(w http.ResponseWriter, req *http.Request, to string) {
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = r.addr
			pr.Out.URL.Path = to
			pr.Out.URL.RawPath = ""
			pr.Out.Host = fleet.Host
			pr.Out.Header.Del("Origin")
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Referer")
			if at, id := panelOf(pr.In); at != "" {
				pr.Out.Header.Set(panelHeader, id) // in its own bucket it is just that
			}
			r.mark(pr.Out.Header)
			// Said for the Origin removed above: the other side counts a
			// review approval only from a person's browser (review.go).
			pr.Out.Header.Del(fromBrowser)
			if pr.In.Header.Get("Origin") != "" {
				pr.Out.Header.Set(fromBrowser, "1")
			}
		},
		Transport:     r.stream.Transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeErr(w, 502, fmt.Errorf("%s: %v", r.name, err))
		},
	}
	if r.bucket != "" {
		rp.ModifyResponse = defuse
	}
	rp.ServeHTTP(w, req)
}

// passedBack are the headers of an engine's answer that reach the browser.
var passedBack = map[string]bool{
	"Content-Type": true, "Content-Length": true, "Content-Encoding": true, "Content-Disposition": true,
	"Cache-Control": true, "Date": true, "Transfer-Encoding": true,
}

// shownAs are the types of an engine's answer that are passed on as they are.
var shownAs = map[string]bool{
	"application/json": true, "text/plain": true, "application/gzip": true, "application/octet-stream": true,
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
}

// defuse makes an engine's answer data and nothing else. It arrives under
// this server's own origin, which holds every bucket: a page or a script in
// it, opened from a link an agent printed, would act as you in all of them.
// So only a few headers and types are passed on, and the browser is told to
// run nothing of it, whatever it says it is.
func defuse(resp *http.Response) error {
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("it answered with a redirect, which is not followed")
	}
	if resp.StatusCode < 200 {
		return fmt.Errorf("unexpected answer %s", resp.Status)
	}
	for k := range resp.Header {
		if !passedBack[k] {
			delete(resp.Header, k)
		}
	}
	ct, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if ct = strings.ToLower(strings.TrimSpace(ct)); !shownAs[ct] {
		resp.Header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	resp.Header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	resp.Header.Set("X-Content-Type-Options", "nosniff")
	resp.Header.Set("Cross-Origin-Resource-Policy", "same-origin")
	return nil
}

// cleanRest refuses a path that would leave the API it is appended to.
func cleanRest(rest string) error {
	if path.Clean("/"+rest) != "/"+strings.TrimSuffix(rest, "/") || strings.ContainsAny(rest, "\\\x00") {
		return fmt.Errorf("bad path %q", rest)
	}
	return nil
}

// maxTermMessage bounds one message of an engine's terminal, for the browser's
// sake.
const maxTermMessage = 64 << 20

// relayTerm connects the browser to a terminal of the remote. The caller,
// handleTermWS, has checked the browser's Origin and Host. typed is called
// for every message of the browser.
func (r remote) relayTerm(w http.ResponseWriter, req *http.Request, typed func()) {
	q := req.URL.Query()
	q.Del("node")
	// As in handleTermWS, the request's context is the sockets' lifetime.
	ctx := req.Context()
	h := http.Header{}
	r.mark(h)
	// The timeout bounds the handshake only; the connection outlives it.
	// The stream client's transport closes the connection of a refused
	// handshake once it has been idle a while. One made just for this socket
	// would not: it has no idle timeout and is never used again. Dial sends no
	// Origin, which the other side would refuse.
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	far, _, err := websocket.Dial(dctx, "ws://"+r.addr+"/ws/term?"+q.Encode(), &websocket.DialOptions{
		HTTPClient: r.stream, HTTPHeader: h,
		Host: fleet.Host,
	})
	cancel()
	if err != nil {
		http.Error(w, r.name+": "+err.Error(), 502)
		return
	}
	// The other side's scrollback comes as one message. It is passed on piece
	// by piece, never held here whole: an engine could send one without end.
	far.SetReadLimit(-1)
	if r.bucket != "" {
		far.SetReadLimit(maxTermMessage)
	}
	// One side going away ends the relay; closing with a handshake tells the
	// other, and so also ends the relay goroutine still reading it.
	defer far.Close(websocket.StatusNormalClosure, "")
	conn, err := acceptWS(w, req)
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	done := make(chan struct{}, 2)
	relay := func(from, to *websocket.Conn, seen func()) {
		defer func() { done <- struct{}{} }()
		for {
			t, msg, err := from.Reader(ctx)
			if err != nil {
				return
			}
			seen()
			out, err := to.Writer(ctx, t)
			if err != nil {
				return
			}
			if _, err := io.Copy(out, msg); err != nil {
				return
			}
			if err := out.Close(); err != nil {
				return
			}
		}
	}
	go relay(far, conn, func() {})
	go relay(conn, far, typed)
	<-done
}
