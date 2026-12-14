// A real multi-crawl application with local-only sources and an authenticated
// proxy for browser integration tests. No scenario configuration is loaded.
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"github.com/iakinsey/delver/api"
	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/originfrontier/crawler"
	ui "github.com/iakinsey/delver/web"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	crawler.RegisterNative()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if os.Getenv("DELVER_WORKSPACE_FIXTURE_MODE") == "frontier-ceiling" {
		if err := runFrontierCeilingFixture(ctx); err != nil {
			panic(err)
		}
		return
	}
	root := os.Getenv("DELVER_WORKSPACE_FIXTURE_ROOT")
	var err error
	if root == "" {
		root, err = os.MkdirTemp("", "delver-workspace-browser-")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(root)
	} else {
		if err = os.MkdirAll(root, 0700); err != nil {
			panic(err)
		}
	}
	var requestEvents struct {
		sync.Mutex
		Rows     []map[string]string
		Attempts map[string]int
	}
	var networkActivity struct {
		sync.Mutex
		Active, Peak int
	}
	var sourceURL string
	page := func(w http.ResponseWriter, r *http.Request) {
		networkActivity.Lock()
		networkActivity.Active++
		if networkActivity.Active > networkActivity.Peak {
			networkActivity.Peak = networkActivity.Active
		}
		networkActivity.Unlock()
		defer func() { networkActivity.Lock(); networkActivity.Active--; networkActivity.Unlock() }()

		outside := sourceURL + "/outside?from=" + url.QueryEscape(r.Host)
		requestEvents.Lock()
		requestEvents.Rows = append(requestEvents.Rows, map[string]string{"host": r.Host, "path": r.URL.Path, "query": r.URL.RawQuery, "user_agent": r.UserAgent(), "time_ms": fmt.Sprint(time.Now().UnixMilli())})
		attempt := 0

		if r.URL.Path == "/retry" {
			if requestEvents.Attempts == nil {
				requestEvents.Attempts = map[string]int{}
			}
			key := r.Host + r.URL.RequestURI()
			requestEvents.Attempts[key]++
			attempt = requestEvents.Attempts[key]
		}
		if len(requestEvents.Rows) > 65536 {
			requestEvents.Rows = append([]map[string]string(nil), requestEvents.Rows[len(requestEvents.Rows)-32768:]...)
		}
		requestEvents.Unlock()
		if strings.HasPrefix(r.URL.Path, "/protection/") {
			switch r.URL.Path {
			case "/protection/list":
				w.Header().Set("Content-Type", "text/plain")
				domain := r.URL.Query().Get("domain")
				if domain == "" {
					domain = "blocked-protection.test"
				}
				fmt.Fprintf(w, "# synthetic feed\n%s\n", domain)
			case "/protection/invalid-list":
				fmt.Fprint(w, "example.test\n*.invalid.test\n")
			case "/protection/unavailable-list":
				http.Error(w, "controlled feed failure", 503)

			case "/protection/pattern":
				w.Header().Set("Content-Type", "text/html")
				n, _ := strconv.ParseInt(r.URL.Query().Get("n"), 10, 64)
				if n < 1 {
					n = 1
				}
				fmt.Fprint(w, `<html><head><title>Controlled pagination</title></head><body><main><h1>Harmless repeated document</h1><p>Deterministic test content.</p>`)
				for j := int64(0); j < 8; j++ {
					fmt.Fprintf(w, `<a href="/protection/pattern?n=%d">Next</a>`, n*8+j+1)
				}
				fmt.Fprint(w, `</main></body></html>`)
			case "/protection/trap":
				w.Header().Set("Content-Type", "text/html")
				family := r.URL.Query().Get("family")
				n, _ := strconv.ParseInt(r.URL.Query().Get("n"), 10, 64)
				if n < 1 {
					n = 1
				}
				fmt.Fprintf(w, `<html><head><title>Fixture %d</title></head><body><header><nav>Directory</nav></header><main><article><h1>Entry %d</h1><p>Distinct words</p><ul>`, n, n)
				for j := int64(0); j < 12; j++ {
					fmt.Fprintf(w, `<li><a data-generated="%d" href="http://%s-%d.invalid/protection/trap?family=%s&amp;n=%d">Entry</a></li>`, n+j, family, j%3, family, n*12+j+1)
				}
				fmt.Fprintf(w, `</ul><a href="http://outside-%s.invalid/protection/good">Outside</a></article></main><footer>Footer</footer></body></html>`, family)
			case "/protection/restricted":
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, "<html><body>synthetic restricted marker</body></html>")
			default:
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, "<html><title>Protection fixture</title><body>Unrelated material.</body></html>")
			}
			return
		}
		if r.URL.Path == "/repeated-root" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><title>Stored family fixture</title></head><body><header><nav>Directory</nav></header><main><article><h1>Shared directory</h1><section>`)
			if r.URL.Query().Get("independent") != "" {
				for i := 0; i < 220; i++ {
					h := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", r.Host, i)))
					fmt.Fprintf(w, "%x ", h[:6])
				}
			} else {
				fmt.Fprint(w, strings.Repeat("apple apricot blueberry raspberry orchard harvest season rainfall sunlight soil crop garden ", 40))
			}
			fmt.Fprint(w, `</section><ul>`)
			for i := 0; i < 12; i++ {
				fmt.Fprintf(w, `<li><a href="http://repeated-peer-%d.invalid/repeated-leaf">Reference %d</a></li>`, i, i)
			}
			fmt.Fprint(w, `</ul></article></main><footer>Directory index</footer></body></html>`)
			return
		}
		if r.URL.Path == "/repeated-leaf" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><main><p>Leaf resource without outgoing destinations.</p></main></body></html>`)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/extension-test/") {
			if strings.HasSuffix(r.URL.Path, "/redirect") {
				http.Redirect(w, r, "archive.PDF?download=1", 302)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			if strings.HasSuffix(r.URL.Path, "/root") {
				fmt.Fprint(w, `<title>Extension fixture</title><a href="archive.ZIP">zip</a><a href="archive.PDF?download=1">pdf</a><a href="archive.docx">docx</a><a href="archive.tar.gz">gz</a><a href="archive.tar.xz">xz</a><a href="archive.zip.html">html</a><a href="redirect">redirect</a>`)
			} else {
				fmt.Fprintf(w, `<title>%s</title><p>Extension fixture</p>`, html.EscapeString(r.URL.Path))
			}
			return
		}
		if r.URL.Path == "/network-small" {
			target := sourceURL
			if strings.HasPrefix(r.Host, "127.0.0.1") {
				target = strings.Replace(sourceURL, "127.0.0.1", "localhost", 1)
			}
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<title>Small network</title><a href="%s/network-small">Neighbor</a>`, target)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/body-") {
			body := bytes.Repeat([]byte("fixture payload "), 8192)
			w.Header().Set("Content-Type", "text/html")
			switch r.URL.Path {
			case "/body-gzip":
				var compressed bytes.Buffer
				writer := gzip.NewWriter(&compressed)
				_, _ = writer.Write(body)
				_ = writer.Close()
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
				_, _ = w.Write(compressed.Bytes())
			case "/body-chunked":
				w.(http.Flusher).Flush()
				_, _ = w.Write(body)
			default:
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				_, _ = w.Write(body)
			}
			return
		}
		if r.URL.Path == "/report-root" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<title>Host report root</title>")
			for _, group := range []string{"a", "b"} {
				for i := 0; i < 30; i++ {
					fmt.Fprintf(w, `<a href="http://report-%s%02d.test/report-node">Host</a>`, group, i)
				}
			}
			fmt.Fprint(w, `<a href="http://deep-0.test/report-deep">Deep</a>`)
			return
		}
		if r.URL.Path == "/report-node" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, "<title>%s</title>", html.EscapeString(r.Host))
			var group string
			var n int
			if strings.HasPrefix(r.Host, "report-a") {
				group = "a"
			} else {
				group = "b"
			}
			fmt.Sscanf(strings.TrimPrefix(r.Host, "report-"+group), "%d", &n)
			for _, step := range []int{1, 2, 3} {
				fmt.Fprintf(w, `<a href="http://report-%s%02d.test/report-node">Neighbor</a>`, group, (n+step)%30)
			}
			if group == "a" && n == 0 {
				fmt.Fprint(w, `<a href="http://bridge.test/report-bridge">Bridge</a>`)
			}
			return
		}
		if r.URL.Path == "/report-bridge" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<title>Bridge</title><a href="http://report-b00.test/report-node">Region B</a>`)
			return
		}
		if r.URL.Path == "/report-deep" {
			w.Header().Set("Content-Type", "text/html")
			var n int
			fmt.Sscanf(strings.TrimPrefix(r.Host, "deep-"), "%d", &n)
			fmt.Fprintf(w, "<title>Depth %d</title>", n)
			if n < 7 {
				fmt.Fprintf(w, `<a href="http://deep-%d.test/report-deep">Next</a>`, n+1)
			}
			return
		}

		if r.URL.Path == "/retry" {
			if attempt <= 2 {
				w.WriteHeader(503)
				fmt.Fprint(w, "retry later")
				return
			}
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<title>Retry recovered</title><p>Recovered request.</p>")
			return
		}
		if r.URL.Path == "/stall" {
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/robots.txt" && strings.HasPrefix(r.Host, "robots-escape.") {
			http.Redirect(w, r, outside, http.StatusFound)
			return
		}
		if r.URL.Path == "/private-feed" {
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<rss version="2.0"><channel><title>Private fixture</title><link>http://%s/private</link><description>Private</description><item><title>Allowed</title><link>http://%s/private-page</link></item><item><title>Outside</title><link>%s</link></item></channel></rss>`, r.Host, r.Host, outside)
			return
		}
		if r.URL.Path == "/private" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<title>Restricted graph</title><p>Private page.</p><a href="/private-page">Allowed</a><a href="%s">Outside</a><a href="/private-redirect">Redirect outside</a>`, outside)
			return
		}
		if r.URL.Path == "/private-redirect" {
			http.Redirect(w, r, outside, http.StatusFound)
			return
		}
		if r.URL.Path == "/private-page" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<title>%s</title><p>Allowed private article.</p>`, html.EscapeString(r.UserAgent()))
			return
		}
		if r.URL.Path == "/robots.txt" {
			fmt.Fprint(w, "User-agent: *\nDisallow: /robots-denied\nAllow: /\n")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/matrix-feed/") {
			token := strings.TrimPrefix(r.URL.Path, "/matrix-feed/")
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<rss version="2.0"><channel><title>Matrix</title><link>http://%s/matrix/%s</link><description>Local fixture</description><item><title>Article</title><link>http://%s/matrix/%s</link></item></channel></rss>`, html.EscapeString(r.Host), token, html.EscapeString(r.Host), token)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/matrix/") {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<title>%s</title><p>Matrix page %s</p>`, html.EscapeString(r.URL.Path), html.EscapeString(r.UserAgent()))
			if !strings.HasSuffix(r.URL.Path, "-child") {
				fmt.Fprintf(w, `<a href="%s-child">Child</a>`, html.EscapeString(r.URL.Path))
			}
			return
		}
		if r.URL.Path == "/feed" {
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<rss version="2.0"><channel><title>Fixture</title><link>%s/site</link><description>Local</description><item><title>Article</title><link>%s/article</link></item></channel></rss>`, sourceURL, sourceURL)
			return
		}
		if r.URL.Path == "/feed-bad" {
			fmt.Fprint(w, "broken feed")
			return
		}
		if r.URL.Path == "/slow" {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
		if r.URL.Path == "/escape" {
			http.Redirect(w, r, strings.Replace(sourceURL, "127.0.0.1", "localhost", 1)+"/outside-redirect", http.StatusFound)
			return
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/redirect-target", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/graph" {
			fmt.Fprintf(w, `<title>Graph root</title><p>Graph root content.</p><a href="/child">Child</a><a href="%s/offsite">Outside</a><a href="/blocked">Blocked</a><a href="/redirect">Redirect</a><a href="/robots-denied">Robots denied</a><a href="%s/subdomain">Subdomain</a><a href="/escape">Escaping redirect</a>`, strings.Replace(sourceURL, "127.0.0.1", "localhost", 1), strings.Replace(sourceURL, "127.0.0.1", "sub.crawl-proxy.invalid", 1))
			return
		}
		if r.URL.Path == "/offsite" {
			fmt.Fprintf(w, `<title>Outside site</title><p>Outside content.</p><a href="%s/second-site">Second outside site</a>`, sourceURL)
			return
		}
		if r.URL.Path == "/child" {
			fmt.Fprint(w, `<title>Child</title><p>Child content.</p><a href="/grandchild">Grandchild</a>`)
			return
		}
		if r.URL.Path == "/site" {
			fmt.Fprint(w, `<title>Workspace site</title><a href="/article">Article</a>`)
		} else {
			fmt.Fprintf(w, "<title>%s</title>", r.URL.Path)
		}
	}
	source := fixtureHTTPServer(http.HandlerFunc(page), "SOURCE", false)
	defer source.Close()
	sourceURL = source.URL
	proxyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("operator:browser-proxy-secret")) {
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		if r.Method == http.MethodConnect {
			host, port, err := net.SplitHostPort(r.Host)
			if err != nil || (host != "127.0.0.1" && host != "localhost") {
				http.Error(w, "local fixture only", 403)
				return
			}
			remote, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), time.Second)
			if err != nil {
				http.Error(w, "tunnel unavailable", 502)
				return
			}
			defer remote.Close()
			conn, buffer, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprint(buffer, "HTTP/1.1 200 Connection Established\r\n\r\n")
			buffer.Flush()
			go func() { io.Copy(remote, buffer); remote.Close() }()
			io.Copy(conn, remote)
			return
		}
		page(w, r)
	})
	proxy := fixtureHTTPServer(proxyHandler, "PROXY", false)
	defer proxy.Close()
	tlsProxy := fixtureHTTPServer(proxyHandler, "TLS_PROXY", true)
	defer tlsProxy.Close()
	tlsSource := fixtureHTTPServer(http.HandlerFunc(page), "TLS_SOURCE", true)
	defer tlsSource.Close()
	// Trust only the local fixture certificates in this fixture process. The
	// production crawler still uses normal system certificate verification.
	roots := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsProxy.Certificate().Raw}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSource.Certificate().Raw})...)
	rootFile := root + "/fixture-ca.pem"
	if err := os.WriteFile(rootFile, roots, 0600); err != nil {
		panic(err)
	}
	os.Setenv("SSL_CERT_FILE", rootFile)
	socks, err := startSOCKSFixture(ctx)
	if err != nil {
		panic(err)
	}
	defer socks.Close()
	address := os.Getenv("DELVER_WORKSPACE_FIXTURE_ADDR")
	if address == "" {
		address = "127.0.0.1:0"
	}
	options := application.Options{DataDirectory: root, Address: address}
	if os.Getenv("DELVER_WORKSPACE_FIXTURE_LEGACY") == "1" {
		registry := root + "/crawls.json"
		if _, e := os.Stat(registry); os.IsNotExist(e) {
			d := application.DefaultCrawlDefinition()
			d.Name = "Migrated crawl"
			d.Seeds = []string{sourceURL + "/site"}
			d.Fetch.Mode = "adaptive"
			d.Fetch.IncreaseStep = 2
			raw, _ := json.Marshal(d)
			var definition map[string]interface{}
			json.Unmarshal(raw, &definition)
			fetch := definition["fetch"].(map[string]interface{})
			delete(fetch, "adjustment_interval")
			fetch["evaluation_window"] = "45s"
			fetch["adjustment_cooldown"] = "60s"
			fetch["process_limit"] = 8
			fetch["process_origin_limit"] = 1
			fetch["process_origin_delay"] = "150ms"
			fetch["latency_inflation"] = 1.5
			raw, _ = json.Marshal(map[string]interface{}{"fixture-legacy": map[string]interface{}{"id": "fixture-legacy", "revision": 1, "definition": definition, "runs": []interface{}{map[string]interface{}{"id": "fixture-history", "version": 1, "state": "stopped", "desired": "stopped", "definition": definition, "summary": map[string]interface{}{"fetch": map[string]interface{}{"process_limit": 0}}}}}})
			if err := os.WriteFile(registry, raw, 0600); err != nil {
				panic(err)
			}
		}
	}
	workspace, err := application.NewWorkspace(ctx, options)
	if err != nil {
		panic(err)
	}
	defer workspace.Close()
	app, _ := application.DefaultApplication(options)
	app.Config.API.StaticFiles = ui.Assets()
	server, cleanup, err := api.NewServerWithOperations(app.Config.API, workspace)
	if err != nil {
		panic(err)
	}
	defer cleanup()
	mux := http.NewServeMux()
	mux.HandleFunc("/fixture/repeated-history", repeatedHistoryFixture(root, workspace))
	mux.HandleFunc("/fixture/atlas-seed", atlasFixture(root, workspace))
	mux.HandleFunc("/fixture/protection-fault", protectionFault(root, workspace))
	mux.HandleFunc("/fixture/cleanup", cleanupGateHandler)
	mux.HandleFunc("/fixture/cleanup-backup", cleanupBackupFixture(root))
	mux.HandleFunc("/fixture/protection-history", protectionHistoryFixture(root, workspace))
	mux.HandleFunc("/fixture/info", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"source": source.URL, "tls_source": tlsSource.URL, "https_proxy": tlsProxy.URL, "socks": "socks5://operator:browser-proxy-secret@" + socks.Addr().String(), "proxy": proxy.URL, "proxy_username": "operator", "proxy_password": "browser-proxy-secret"})
	})
	mux.HandleFunc("/fixture/socks-events", func(w http.ResponseWriter, r *http.Request) {
		socksEvents.Lock()
		defer socksEvents.Unlock()
		json.NewEncoder(w).Encode(socksEvents.Rows)
	})
	mux.HandleFunc("/fixture/network-activity", func(w http.ResponseWriter, r *http.Request) {
		networkActivity.Lock()
		defer networkActivity.Unlock()
		if r.Method == "POST" {
			networkActivity.Peak = networkActivity.Active
		}
		json.NewEncoder(w).Encode(map[string]int{"active": networkActivity.Active, "peak": networkActivity.Peak})
	})
	mux.HandleFunc("/fixture/request-events", func(w http.ResponseWriter, r *http.Request) {
		requestEvents.Lock()
		defer requestEvents.Unlock()
		rows := requestEvents.Rows
		if agent := r.URL.Query().Get("user_agent"); agent != "" {
			rows = nil
			for _, row := range requestEvents.Rows {
				if row["user_agent"] == agent {
					rows = append(rows, row)
				}
			}
		}
		json.NewEncoder(w).Encode(rows)
	})
	mux.HandleFunc("/fixture/pressure", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Token string `json:"token"`
			Fail  bool   `json:"fail"`
		}
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&p) != nil || p.Token == "" {
			http.Error(w, "invalid pressure control", 400)
			return
		}
		pressureFlag(p.Token).Store(p.Fail)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/fixture/recovery", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Token string `json:"token"`
			Fail  bool   `json:"fail"`
		}
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&p) != nil || p.Token == "" {
			http.Error(w, "invalid fixture control", 400)
			return
		}
		failureFlag(p.Token).Store(p.Fail)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", server.Handler)
	server.Handler = mux
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		panic(err)
	}
	if state := os.Getenv("DELVER_WORKSPACE_FIXTURE_STATE_FILE"); state != "" {
		data, _ := json.Marshal(map[string]string{"url": "http://" + listener.Addr().String(), "storage": root})
		if err := os.WriteFile(state, data, 0600); err != nil {
			panic(err)
		}
	}
	go server.Serve(listener)
	<-ctx.Done()
	stop, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	server.Shutdown(stop)
}

func fixtureHTTPServer(handler http.Handler, key string, tls bool) *httptest.Server {
	server := httptest.NewUnstartedServer(handler)
	if address := os.Getenv("DELVER_WORKSPACE_FIXTURE_" + key + "_ADDR"); address != "" {
		server.Listener.Close()
		listener, err := net.Listen("tcp", address)
		if err != nil {
			panic(err)
		}
		server.Listener = listener
	}
	if tls {
		server.EnableHTTP2 = key == "TLS_SOURCE"
		server.StartTLS()
	} else {
		server.Start()
	}
	return server
}
