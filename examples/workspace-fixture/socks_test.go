package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type shortHandshakeConn struct{ net.Conn }

func (c shortHandshakeConn) SetDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		deadline = time.Now().Add(500 * time.Millisecond)
	}
	return c.Conn.SetDeadline(deadline)
}

func TestSOCKSHandshakeDeadlineDoesNotTruncateResponse(t *testing.T) {
	t.Setenv("DELVER_WORKSPACE_FIXTURE_MODE", "frontier-ceiling")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(650 * time.Millisecond) // Response outlives the handshake deadline.
		io.WriteString(w, "synthetic response")
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DELVER_WORKSPACE_FIXTURE_HTTP_PORT", port)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, proxy := net.Pipe()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { serveSOCKSFixture(ctx, shortHandshakeConn{proxy}); close(done) }()
	if _, err := client.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	response := make([]byte, 2)
	if _, err := io.ReadFull(client, response); err != nil || response[1] != 0 {
		t.Fatal("SOCKS authentication", response, err)
	}
	host := "synthetic.onion"
	request := append([]byte{5, 1, 0, 3, byte(len(host))}, []byte(host)...)
	request = append(request, 0, 80)
	if _, err := client.Write(request); err != nil {
		t.Fatal(err)
	}
	response = make([]byte, 10)
	if _, err := io.ReadFull(client, response); err != nil || response[1] != 0 {
		t.Fatal("SOCKS connection", response, err)
	}
	if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: synthetic.onion\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || strings.TrimSpace(string(body)) != "synthetic response" {
		t.Fatal("proxy truncated response at handshake deadline", string(body), err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled SOCKS fixture did not exit")
	}
}
