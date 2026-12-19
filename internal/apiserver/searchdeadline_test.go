package apiserver

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/registry/rest"

	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

const largeResponseBytes = 32 << 20

// largeQueries answers a search named "large" with more than the buffers
// between a server and a client hold.
type largeQueries struct{ blockingQueries }

func (*largeQueries) Create(_ context.Context, obj runtime.Object, _ rest.ValidateObjectFunc, _ *metav1.CreateOptions) (runtime.Object, error) {
	if query := obj.(*v1alpha1.AuditLogQuery); query.Name == "large" {
		query.Spec.Filter = strings.Repeat("x", largeResponseBytes)
	}
	return obj, nil
}

// pausedConn stops reading from the server once paused.
type pausedConn struct {
	net.Conn
	paused *atomic.Bool
	closed chan struct{}
}

func (c *pausedConn) Read(p []byte) (int, error) {
	if c.paused.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Read(p)
}

func startSearchTestServer(t *testing.T) string {
	t.Helper()
	queueTimeout, writeTimeout := searchQueueTimeout, responseWriteTimeout
	searchQueueTimeout, responseWriteTimeout = 5*time.Second, 500*time.Millisecond
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	handler, listener := newSearchTestServerOn(t, listener, &largeQueries{}, 1, 1)
	server := httptest.NewUnstartedServer(handler)
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		searchQueueTimeout, responseWriteTimeout = queueTimeout, writeTimeout
	})
	return server.URL
}

func searchClient(t *testing.T, http2 bool, paused *atomic.Bool) *http.Client {
	t.Helper()
	closed := make(chan struct{})
	transport := &http.Transport{
		TLSClientConfig:    &tls.Config{InsecureSkipVerify: true},
		ForceAttemptHTTP2:  http2,
		DisableCompression: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			return &pausedConn{Conn: conn, paused: paused, closed: closed}, err
		},
	}
	t.Cleanup(func() { close(closed); transport.CloseIdleConnections() })
	return &http.Client{Transport: transport}
}

func postSearch(t *testing.T, client *http.Client, url, userName, queryName string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/apis/activity.miloapis.com/v1alpha1/auditlogqueries",
		strings.NewReader(`{"apiVersion":"activity.miloapis.com/v1alpha1","kind":"AuditLogQuery","metadata":{"name":"`+queryName+`"}}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User", userName)
	response, err := client.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

// A client that stops reading its response gives up its turn, so that other
// searches are served.
func TestSearchResponseHasWriteDeadline(t *testing.T) {
	for _, tc := range []struct {
		name        string
		http2       bool
		pauseSocket bool
	}{
		{"HTTP/2 client that stops reading the response", true, false},
		{"HTTP/2 client that stops reading the connection", true, true},
		{"HTTP/1.1 client that stops reading the response", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := startSearchTestServer(t)
			var paused atomic.Bool
			response := postSearch(t, searchClient(t, tc.http2, &paused), url, "alice", "large")
			require.Equal(t, http.StatusCreated, response.StatusCode)
			require.Equal(t, tc.http2, response.ProtoMajor == 2)
			paused.Store(tc.pauseSocket)

			other := postSearch(t, searchClient(t, tc.http2, new(atomic.Bool)), url, "bob", "quick")
			require.Equal(t, http.StatusCreated, other.StatusCode, "another user is served")
		})
	}
}

// A connection that served a search stays usable after the deadline passes.
func TestConnectionOutlivesSearchWriteDeadline(t *testing.T) {
	for _, http2 := range []bool{true, false} {
		url := startSearchTestServer(t)
		client := searchClient(t, http2, new(atomic.Bool))
		response := postSearch(t, client, url, "alice", "quick")
		_, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		time.Sleep(2 * responseWriteTimeout)

		var reused bool
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
			http.MethodGet, url+"/apis/activity.miloapis.com/v1alpha1", nil)
		require.NoError(t, err)
		response, err = client.Do(req)
		require.NoError(t, err)
		_, err = io.ReadAll(response.Body)
		require.NoError(t, err)
		require.True(t, reused, "the search's connection serves the next request")
	}
}

func TestStalledWriteConnKeepsTheEarlierDeadline(t *testing.T) {
	local, remote := net.Pipe()
	defer remote.Close()
	conn := &stalledWriteConn{Conn: local, timeout: time.Hour}
	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(20*time.Millisecond)))
	_, err := conn.Write([]byte("x"))
	require.ErrorContains(t, err, "timeout")
}
