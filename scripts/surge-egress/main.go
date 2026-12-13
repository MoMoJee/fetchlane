// surge-egress is a loopback HTTP proxy for an isolated acceptance instance.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
)

type gateway struct {
	hosts    map[string]bool
	pause    string
	probe    string
	upstream *http.Transport
	dial     func(context.Context, string, string) (net.Conn, error)
}

func main() {
	listen := flag.String("listen", "127.0.0.1:0", "loopback TCP listener")
	hostList := flag.String("hosts", "", "comma-separated exact public fixture hostnames")
	probe := flag.String("probe", "", "small public readiness target on the host list")
	pause := flag.String("pause-file", "", "reject data and readiness while this file exists")
	flag.Parse()
	ip, _, err := net.SplitHostPort(*listen)
	addr, _ := netip.ParseAddr(ip)
	if err != nil || !addr.IsLoopback() {
		log.Fatal("listen must be a loopback TCP address")
	}
	g := &gateway{hosts: map[string]bool{}, pause: *pause, probe: *probe,
		upstream: &http.Transport{DialContext: surge.DialPublic, DisableCompression: true, ResponseHeaderTimeout: 15 * time.Second}, dial: surge.DialPublic}
	for _, host := range strings.Split(*hostList, ",") {
		if strings.ContainsAny(host, "/:#?@") || !surge.AcceptsSource(downloaders.Source{Kind: "url", URL: "https://" + host}) {
			log.Fatal("hosts must contain exact public fixture hostnames")
		}
		g.hosts[canonicalHost(host)] = true
	}
	u, err := url.Parse(g.probe)
	if err != nil || !g.accepts(u) {
		log.Fatal("probe must use an approved public fixture host")
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("candidate gateway listening on %s", ln.Addr())
	server := &http.Server{Handler: g, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10}
	log.Fatal(server.Serve(ln))
}

func canonicalHost(host string) string { return strings.ToLower(strings.TrimSuffix(host, ".")) }

func (g *gateway) accepts(u *url.URL) bool {
	return u != nil && g.hosts[canonicalHost(u.Hostname())] && surge.AcceptsSource(downloaders.Source{Kind: "url", URL: u.String()})
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.pause != "" {
		if _, err := os.Stat(g.pause); !errors.Is(err, os.ErrNotExist) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	if r.Method == http.MethodGet && r.RequestURI == "/readyz" {
		g.readiness(w, r)
		return
	}
	if r.Method == http.MethodConnect {
		g.connect(w, r)
		return
	}
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.URL.Scheme != "http" || !g.accepts(r.URL) || r.ContentLength != 0 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), nil)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for _, name := range []string{"Accept", "Accept-Encoding", "If-Match", "If-Modified-Since", "If-None-Match", "If-Range", "If-Unmodified-Since", "Range", "User-Agent"} {
		for _, value := range r.Header.Values(name) {
			out.Header.Add(name, value)
		}
	}
	response, err := g.upstream.RoundTrip(out)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	for _, name := range []string{"Accept-Ranges", "Content-Disposition", "Content-Encoding", "Content-Length", "Content-Range", "Content-Type", "ETag", "Last-Modified", "Location", "Retry-After"} {
		for _, value := range response.Header.Values(name) {
			w.Header().Add(name, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

func (g *gateway) readiness(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.probe, nil)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	res, err := g.upstream.RoundTrip(req)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer res.Body.Close()
	n, err := io.Copy(io.Discard, io.LimitReader(res.Body, 4097))
	if err != nil || n > 4096 || (res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (g *gateway) connect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.RequestURI)
	if err != nil || port != "443" || !g.hosts[canonicalHost(host)] {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	remote, err := g.dial(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer remote.Close()
	client, buffer, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	deadline := time.Now().Add(15 * time.Minute)
	_ = remote.SetDeadline(deadline)
	_ = client.SetDeadline(deadline)
	if _, err := fmt.Fprint(buffer, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || buffer.Flush() != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(remote, buffer)
		_ = remote.Close()
		close(done)
	}()
	_, _ = io.Copy(client, remote)
	_ = client.Close()
	<-done
}
