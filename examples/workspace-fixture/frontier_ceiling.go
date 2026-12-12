package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// A synthetic local-only response source for captured-URL pipeline replays.
// The SOCKS fixture always forwards to this loopback listener, never to the
// requested destination. PrivateNetwork provides an independent isolation gate.
func runFrontierCeilingFixture(ctx context.Context) error {
	port, err := strconv.Atoi(os.Getenv("DELVER_WORKSPACE_FIXTURE_HTTP_PORT"))
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("valid fixture HTTP port required")
	}
	bytes := 233 << 10
	if value := os.Getenv("DELVER_FRONTIER_FIXTURE_BYTES"); value != "" {
		bytes, err = strconv.Atoi(value)
		if err != nil || bytes < 8192 || bytes > 4<<20 {
			return fmt.Errorf("fixture response bytes must be 8192–4194304")
		}
	}
	latency := 200 * time.Millisecond
	if value := os.Getenv("DELVER_FRONTIER_FIXTURE_LATENCY"); value != "" {
		latency, err = time.ParseDuration(value)
		if err != nil || latency < 0 || latency > 10*time.Second {
			return fmt.Errorf("invalid fixture latency")
		}
	}
	mode := os.Getenv("DELVER_FRONTIER_FIXTURE_ENCODING")
	if mode == "" {
		mode = "known"
	}
	if mode != "known" && mode != "chunked" && mode != "gzip" {
		return fmt.Errorf("fixture encoding must be known, chunked, or gzip")
	}
	urls, poolHash, err := ceilingURLs()
	if err != nil {
		return err
	}
	// Four references per destination exercise duplicate discoveries while
	// retaining approximately the recorded mean of 144 distinct links/page.
	linkCount := 576
	if value := os.Getenv("DELVER_FRONTIER_FIXTURE_LINKS"); value != "" {
		linkCount, err = strconv.Atoi(value)
		if err != nil || linkCount < 0 || linkCount > 2048 {
			return fmt.Errorf("fixture links must be 0–2048")
		}
	}
	uniqueLinks := false
	if value := os.Getenv("DELVER_FRONTIER_FIXTURE_UNIQUE_LINKS"); value != "" {
		uniqueLinks, err = strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid unique-link fixture mode")
		}
	}
	var attempts, completed, active, cancelled, waitNS, writeNS atomic.Int64
	var userAgentMismatches, hostMismatches atomic.Int64
	expectedUserAgent := os.Getenv("DELVER_FRONTIER_FIXTURE_EXPECTED_USER_AGENT")
	mux := http.NewServeMux()
	mux.HandleFunc("/fixture/metrics", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"attempts": attempts.Load(), "completed": completed.Load(), "active": active.Load(), "cancelled": cancelled.Load(), "response_bytes": bytes, "latency_ns": int64(latency), "encoding": mode, "unique_links": uniqueLinks, "wait_ns": waitNS.Load(), "write_ns": writeNS.Load(), "user_agent_mismatches": userAgentMismatches.Load(), "host_mismatches": hostMismatches.Load()})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if expectedUserAgent != "" && r.UserAgent() != expectedUserAgent {
			userAgentMismatches.Add(1)
			http.Error(w, "fixture User-Agent mismatch", 400)
			return
		}
		host := r.Host
		if name, _, e := net.SplitHostPort(host); e == nil {
			host = name
		}
		if !strings.HasSuffix(strings.ToLower(host), ".onion") {
			hostMismatches.Add(1)
			http.Error(w, "fixture hostname restriction mismatch", 400)
			return
		}
		attempts.Add(1)
		active.Add(1)
		defer active.Add(-1)
		waitStarted := time.Now()
		timer := time.NewTimer(latency)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			cancelled.Add(1)
			return
		case <-timer.C:
		}
		waitNS.Add(int64(time.Since(waitStarted)))
		id := sha256.Sum256([]byte(r.Host + r.URL.RequestURI()))
		prefix := fmt.Sprintf("<!doctype html><html><head><title>Controlled page %x</title></head><body>", id[:8])
		var links strings.Builder
		start := binary.BigEndian.Uint64(id[:8]) % uint64(len(urls))
		for j := 0; j < linkCount; j++ {
			destination := urls[(int(start)+j/4)%len(urls)]
			if uniqueLinks {
				u, e := url.Parse(destination)
				if e != nil {
					http.Error(w, "invalid fixture destination", 500)
					return
				}
				query := u.Query()
				query.Set("fixture", fmt.Sprintf("%x", id[:8]))
				u.RawQuery = query.Encode()
				destination = u.String()
			}
			link := `<a href="` + html.EscapeString(destination) + `">Controlled link</a>`
			if len(prefix)+links.Len()+len(link) > bytes/2 {
				break
			}
			links.WriteString(link)
		}
		prefix += links.String()
		body := ceilingBody(prefix, bytes)
		writeStarted := time.Now()
		defer func() { writeNS.Add(int64(time.Since(writeStarted))) }()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch mode {
		case "known":
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			if _, e := w.Write([]byte(body)); e != nil {
				cancelled.Add(1)
				return
			}
		case "chunked":
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			for offset := 0; offset < len(body); {
				end := offset + 4096
				if end > len(body) {
					end = len(body)
				}
				if _, e := w.Write([]byte(body[offset:end])); e != nil {
					cancelled.Add(1)
					return
				}
				w.(http.Flusher).Flush()
				offset = end
			}
		case "gzip":
			w.Header().Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(w)
			if _, e := z.Write([]byte(body)); e != nil {
				z.Close()
				cancelled.Add(1)
				return
			}
			if e := z.Close(); e != nil {
				cancelled.Add(1)
				return
			}
		}
		completed.Add(1)
	})
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go server.Serve(listener)
	if value := os.Getenv("DELVER_WORKSPACE_FIXTURE_HTTPS_PORT"); value != "" {
		securePort, e := strconv.Atoi(value)
		if e != nil || securePort < 1 || securePort > 65535 || securePort == port {
			return fmt.Errorf("valid distinct fixture HTTPS port required")
		}
		config, cert, e := ceilingTLS()
		if e != nil {
			return e
		}
		if path := os.Getenv("DELVER_WORKSPACE_FIXTURE_CA_FILE"); path == "" {
			return fmt.Errorf("fixture CA output file required for HTTPS")
		} else if e = os.WriteFile(path, cert, 0600); e != nil {
			return e
		}
		secure, e := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(securePort)))
		if e != nil {
			return e
		}
		defer secure.Close()
		secureServer := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		defer secureServer.Close()
		go secureServer.Serve(tls.NewListener(secure, config))
	}
	socks, err := startSOCKSFixture(ctx)
	if err != nil {
		return err
	}
	defer socks.Close()
	json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"fixture_ready": true, "http": listener.Addr().String(), "socks": socks.Addr().String(), "encoding": mode, "captured_urls": len(urls), "captured_urls_sha256": poolHash, "requested_links": linkCount})
	<-ctx.Done()
	stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return server.Shutdown(stop)
}

func ceilingURLs() ([]string, string, error) {
	path, want := os.Getenv("DELVER_FRONTIER_FIXTURE_URLS"), os.Getenv("DELVER_FRONTIER_FIXTURE_URLS_SHA256")
	if path == "" || len(want) != 64 {
		return nil, "", fmt.Errorf("verified captured URL pool and SHA256 are required")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	if info.Size() > 64<<20 {
		return nil, "", fmt.Errorf("captured URL pool exceeds 64 MiB")
	}
	h := sha256.New()
	scan := bufio.NewScanner(io.TeeReader(f, h))
	scan.Buffer(make([]byte, 64<<10), 64<<10)
	var urls []string
	for scan.Scan() {
		raw := scan.Text()
		u, e := url.Parse(raw)
		if e != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || !strings.HasSuffix(strings.ToLower(u.Hostname()), ".onion") {
			return nil, "", fmt.Errorf("captured fixture URL violates the scoped input policy")
		}
		urls = append(urls, raw)
		if len(urls) > 200000 {
			return nil, "", fmt.Errorf("captured URL pool exceeds 200,000 entries")
		}
	}
	if err = scan.Err(); err != nil {
		return nil, "", err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != want || len(urls) == 0 {
		return nil, "", fmt.Errorf("captured URL pool checksum mismatch or empty input")
	}
	return urls, actual, nil
}

func ceilingBody(prefix string, size int) string {
	const fragment = "<section><p>Controlled ordinary fixture material 12345.</p></section>"
	const suffix = "</body></html>"
	remaining := size - len(prefix) - len(suffix)
	return prefix + strings.Repeat(fragment, remaining/len(fragment)) + strings.Repeat(" ", remaining%len(fragment)) + suffix
}
