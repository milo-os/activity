package apiserver

import (
	"net"
	"net/http"
	"sync"
	"time"

	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/endpoints/responsewriter"
	"k8s.io/klog/v2"
)

// responseWriteTimeout is how long a search has to write its response, and how
// long any connection may go without accepting data. A 4 MiB page needs about
// 1.1 Mbit/s to arrive in this time, and less when the client accepts gzip.
var responseWriteTimeout = 30 * time.Second

// withSearchWriteDeadline bounds how long a search takes to write its response,
// so that a client that reads slowly gives up its turn. The server's request
// timeout can't do this, because it waits for a write in progress to finish.
//
// It has to wrap the whole handler chain. The request timeout can return while
// the handlers inside it still run, and the connection may by then serve
// another request.
func withSearchWriteDeadline(next http.Handler, resolver request.RequestInfoResolver, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		info, err := resolver.NewRequestInfo(req)
		if err != nil || !isSearch(info) {
			next.ServeHTTP(w, req)
			return
		}
		next.ServeHTTP(responsewriter.WrapForHTTP1Or2(&deadlineWriter{ResponseWriter: w, timeout: timeout}), req)
	})
}

// deadlineWriter sets the write deadline when the response starts.
type deadlineWriter struct {
	http.ResponseWriter
	timeout time.Duration
	start   sync.Once
}

func (w *deadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *deadlineWriter) WriteHeader(code int) {
	w.setDeadline()
	w.ResponseWriter.WriteHeader(code)
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	w.setDeadline()
	return w.ResponseWriter.Write(p)
}

func (w *deadlineWriter) setDeadline() {
	w.start.Do(func() {
		if err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(w.timeout)); err != nil {
			klog.ErrorS(err, "Could not limit how long a search response takes to write")
		}
	})
}

// stalledWriteListener closes connections whose peer accepts no data for the
// timeout. An HTTP/2 write deadline resets only its own stream, and the reset
// can't be sent to a peer that has stopped reading the connection.
type stalledWriteListener struct {
	net.Listener
	timeout time.Duration
}

func (l stalledWriteListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &stalledWriteConn{Conn: conn, timeout: l.timeout}, nil
}

type stalledWriteConn struct {
	net.Conn
	timeout time.Duration

	mu       sync.Mutex
	deadline time.Time // set by the server, zero for none
}

func (c *stalledWriteConn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

func (c *stalledWriteConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = t
	return c.Conn.SetWriteDeadline(t)
}

func (c *stalledWriteConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	deadline := time.Now().Add(c.timeout)
	if !c.deadline.IsZero() && c.deadline.Before(deadline) {
		deadline = c.deadline
	}
	err := c.Conn.SetWriteDeadline(deadline)
	c.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}
