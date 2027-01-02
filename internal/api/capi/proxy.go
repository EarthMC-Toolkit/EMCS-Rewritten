package capi

import (
	"bytes"
	"emcsrw/pkg/utils/logutil"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

var noRedirectClient = &http.Client{
	Timeout: 60 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many redirects. sussy baka")
		}

		logutil.Println(logutil.BLUE, "allowed redirect to: ", req.URL.String())
		return nil
	},
}

// A simple CORS reverse proxy, where only a whitelist of hosts are allowed.
type Proxy struct {
	clientLimiterReg *ClientLimiterRegistry // Registry for managing client-specific rate limiters.
	rpm              int                    // Requests per minute allowed for this proxy.

	allowedHosts  []string // List of allowed hostnames for the proxy. nil = all hosts allowed (default), empty slice = no hosts allowed.
	maxBodySizeMB uint8    // Maximum allowed request body size in megabytes. Defaults to 10.
}

func NewProxy(reg *ClientLimiterRegistry, reqPerMin uint8) *Proxy {
	return &Proxy{clientLimiterReg: reg, rpm: int(reqPerMin), allowedHosts: nil, maxBodySizeMB: 10}
}

func (p *Proxy) SetAllowedHosts(hosts []string) *Proxy {
	p.allowedHosts = hosts
	return p
}

func (p *Proxy) SetMaxBodySize(mb uint8) *Proxy {
	p.maxBodySizeMB = mb
	return p
}

// Handles CORS preflight, parses the target URL and forwards the request to the upstream HTTPS endpoint.
func (p *Proxy) handler(w http.ResponseWriter, req *http.Request) {
	turl, err := p.getTargetUrl(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !p.clientLimiterReg.allow(req, p.rpm) {
		http.Error(w, "Rate Limit Exceeded", http.StatusTooManyRequests)
		return
	}

	p.forward(w, req, turl)
}

// Extracts and validates the target URL from the raw request query string.
func (p *Proxy) getTargetUrl(r *http.Request) (*url.URL, error) {
	targetParam := r.URL.Query().Get("target")
	if targetParam == "" {
		return nil, errors.New("missing target param")
	}
	if strings.Count(strings.ToLower(targetParam), "https://") > 2 {
		return nil, errors.New("target exceeded max 2 embedded urls")
	}

	u, err := url.Parse(targetParam)
	if err != nil {
		return nil, errors.New("failed to parse target: " + err.Error())
	}
	if u.Host == "" {
		return nil, errors.New("failed to parse target: empty host")
	}
	if u.Scheme != "https" {
		return nil, errors.New("invalid target. scheme must be https")
	}

	// In case we are retrieving an archive we need to allow that, but perform some extra
	// validations to avoid malicious rogue actors that want to molest our proxy >:(
	host := u.Hostname()
	if strings.EqualFold(host, "web.archive.org") {
		idx := strings.Index(strings.ToLower(u.Path), "https://")
		if idx == -1 {
			return nil, errors.New("no embedded url")
		}

		innerURL, err := url.Parse(u.Path[idx:])
		if err != nil {
			return nil, errors.New("invalid url given to wayback")
		}
		if innerURL.Host == "" {
			return nil, errors.New("missing host in wayback url")
		}
		if innerURL.Scheme != "https" {
			return nil, errors.New("invalid target. scheme must be https")
		}

		host = innerURL.Hostname()
	}

	// No archive and not allowed host, NONE SHALL PASS
	if !p.isAllowedHost(host) {
		return nil, fmt.Errorf("blocked host \"%s\". target must ultimately point to %s", u.Hostname(), p.allowedHosts[0])
	}

	return u, nil
}

func (p *Proxy) isAllowedHost(hostname string) bool {
	if p.allowedHosts == nil {
		return true // No hosts restriction, all allowed.
	}

	return slices.ContainsFunc(p.allowedHosts, func(host string) bool {
		return strings.EqualFold(host, hostname)
	})
}

// Proxies the request to the validated HTTPS target, buffering the request body
// for safe forwarding and streaming the upstream response back to the client.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, targetUrl *url.URL) {
	r.Body = http.MaxBytesReader(w, r.Body, int64(p.maxBodySizeMB)*1_000_000)

	reqBody, err := cloneBody(r)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}

		http.Error(w, "failed to read req body", http.StatusBadRequest)
		return
	}

	req, err := http.NewRequest(r.Method, targetUrl.String(), bytes.NewReader(reqBody))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	req.Header = sanitizeHeader(r)

	resp, err := noRedirectClient.Do(req)
	if err != nil {
		http.Error(w, "fetch failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}

	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func cloneBody(r *http.Request) ([]byte, error) {
	if r.ContentLength <= 0 {
		return nil, nil
	}

	return io.ReadAll(r.Body)
}

// Copies the Header from r and removes browser-specific context and fingerprinting
// fields that are not required for upstream API compatibility or proxy functionality.
//
// It also adds privacy fields to the header that the upstream server can optionally respect.
func sanitizeHeader(r *http.Request) http.Header {
	h := r.Header.Clone() // Copy header fields from the original req

	// Remove fingerprinting and tracking fields
	h.Del("Referer")
	h.Del("Sec-Fetch-Dest")
	h.Del("Sec-Fetch-Mode")
	h.Del("Sec-Fetch-Site")
	h.Del("Sec-Fetch-User")
	h.Del("Sec-Ch-Ua")
	h.Del("Sec-CH-UA")
	h.Del("Sec-Ch-Ua-Mobile")
	h.Del("Sec-CH-UA-Mobile")
	h.Del("Sec-Ch-Ua-Platform")
	h.Del("Sec-CH-UA-Platform")
	h.Del("Sec-Ch-Ua-Platform-Version")
	h.Del("Sec-CH-UA-Platform-Version")
	h.Del("Sec-Ch-Ua-Full-Version-List")
	h.Del("Sec-CH-UA-Full-Version-List")

	// Privacy (bc why not)
	h.Set("DNT", "1")
	h.Set("X-Do-Not-Track", "1")
	h.Set("Sec-GPC", "1")

	return h
}
