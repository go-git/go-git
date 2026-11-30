package test

import (
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

// testProxy is a minimal HTTP/HTTPS proxy for testing.
type testProxy struct {
	proxiedRequests *int32
}

func NewTestProxy(proxiedRequests *int32) *testProxy {
	return &testProxy{proxiedRequests: proxiedRequests}
}

func (p *testProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Check proxy authentication
	user, pass, _ := parseBasicAuth(r.Header.Get("Proxy-Authorization"))
	if user != "user" || pass != "pass" {
		http.Error(w, "Proxy Authentication Required", http.StatusProxyAuthRequired)
		return
	}

	if r.Method == http.MethodConnect {
		// HTTPS proxy: handle CONNECT requests
		p.handleConnect(w, r)
	} else {
		// HTTP proxy: forward the request
		p.handleHTTP(w, r)
	}
}

func (p *testProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	// Only allow connections to github.com for HTTPS tests
	if !strings.Contains(r.Host, "github.com") && !strings.Contains(r.Host, "localhost") {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	atomic.AddInt32(p.proxiedRequests, 1)

	// Establish connection to the target
	targetConn, err := net.Dial("tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	// Hijack the connection first
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
		targetConn.Close()
		return
	}

	clientConn, _, err := hijacker.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		targetConn.Close()
		return
	}

	// Send 200 Connection Established response manually after hijacking
	_, err = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	if err != nil {
		targetConn.Close()
		clientConn.Close()
		return
	}

	// Tunnel data between client and target.
	// Use one goroutine for client->target, current goroutine for target->client.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(targetConn, clientConn)
		targetConn.Close() // Signal EOF to the other direction
	}()

	_, _ = io.Copy(clientConn, targetConn)
	clientConn.Close() // Signal EOF to the other direction

	wg.Wait()
}

func (p *testProxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	// Only allow requests to localhost for HTTP tests
	if !strings.Contains(r.Host, "localhost") {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	atomic.AddInt32(p.proxiedRequests, 1)

	// Create a new request to the target
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""

	// Remove hop-by-hop headers
	hopHeaders := []string{
		"Connection",
		"Proxy-Connection", // non-standard but still sent by some proxies
		"Keep-Alive",
		"Proxy-Authorization",
		"TE",
		"Trailer",
		"Transfer-Encoding",
		"Upgrade",
	}
	for _, h := range hopHeaders {
		outReq.Header.Del(h)
	}

	resp, err := http.DefaultTransport.RoundTrip(outReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Copy response headers
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// adapted from https://github.com/golang/go/blob/2ef70d9d0f98832c8103a7968b195e560a8bb262/src/net/http/request.go#L959
func parseBasicAuth(auth string) (username, password string, ok bool) {
	const prefix = "Basic "
	if len(auth) < len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return "", "", false
	}
	c, err := base64.StdEncoding.DecodeString(auth[len(prefix):])
	if err != nil {
		return "", "", false
	}
	cs := string(c)
	username, password, ok = strings.Cut(cs, ":")
	if !ok {
		return "", "", false
	}
	return username, password, true
}
