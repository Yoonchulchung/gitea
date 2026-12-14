// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package company

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
)

// The egress broker: how an app with no network of its own reaches the few
// hosts an admin has approved.
//
// A sandboxed app cannot open a connection to anywhere — that is the point of
// the sandbox — but its run/ directory is bind-mounted read-write, and a unix
// socket is a file, not a network. So the platform listens on a socket inside
// that directory and forwards approved requests on the app's behalf. This is
// the same trick that makes the app reachable at all (the proxy dials
// run/app.sock from outside), pointed the other way.
//
// What this buys over a firewall, and why it exists instead of one (no root
// here anyway): policy by method and path, not just host and port; a complete
// audit log of every outbound request, because every one passes through this
// function; and the app never holds the credentials for the systems it talks
// to — it cannot leak what it never had.
//
// The department-side convention is three lines, documented in
// docs/company/app-platform.md:
//
//	import httpx, os
//	web = httpx.Client(transport=httpx.HTTPTransport(uds=os.environ["BROKER_SOCKET"]))
//	r = web.get("http://erp.internal.company.com/api/v1/employees")
//
// The URL names the real host and stays http:// — inside the socket there is
// no network to protect, and an https URL would make the client attempt TLS
// against the broker itself. The broker reads the Host header, checks the
// allowlist, and makes the real request over https.

// brokerRequestTimeout bounds one outbound call. Generous, because reports
// against slow internal systems are the normal case here — but bounded,
// because an app must not be able to hold broker goroutines open forever.
const brokerRequestTimeout = 60 * time.Second

// appBroker is one app's listener.
type appBroker struct {
	owner, repo string
	server      *http.Server
	listener    net.Listener

	// Hijacked tunnels, which server.Close does not reach.
	tunnelsMu sync.Mutex
	tunnels   map[net.Conn]struct{}
	closed    bool

	// Hosts and methods already being added to the allowlist, so a busy app
	// does not commit one per request while the first commit lands.
	grantedMu sync.Mutex
	granted   map[string]bool
}

var (
	brokersMu sync.Mutex
	brokers   = map[string]*appBroker{} // appKey
)

// startBroker begins listening for one app, replacing any previous listener.
// Called from the app start path when its network mode is broker; a failure
// is returned rather than logged because an app approved for outbound access
// whose broker silently failed to start would see every call refused with no
// hint that the platform, not the policy, is what broke.
func startBroker(owner, repo string, p appPaths) error {
	stopBroker(owner, repo)

	socket := p.broker
	_ = os.Remove(socket) // ours alone; the app only ever dials it
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("the outbound broker could not listen: %w", err)
	}
	// The app runs as the same account, but the socket should still not be
	// wider than it has to be.
	_ = os.Chmod(socket, 0o600)

	b := &appBroker{owner: owner, repo: repo, tunnels: map[net.Conn]struct{}{}, granted: map[string]bool{}}
	b.server = &http.Server{
		Handler:           http.HandlerFunc(b.serve),
		ReadHeaderTimeout: 10 * time.Second,
	}
	b.listener = listener

	brokersMu.Lock()
	brokers[appKey(owner, repo)] = b
	brokersMu.Unlock()

	go func() {
		if err := b.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Error("company: broker for %s/%s: %v", owner, repo, err)
		}
	}()
	return nil
}

func brokerRunning(owner, repo string) bool {
	brokersMu.Lock()
	defer brokersMu.Unlock()
	return brokers[appKey(owner, repo)] != nil
}

// stopBroker shuts one app's listener down with its app.
func stopBroker(owner, repo string) {
	brokersMu.Lock()
	b := brokers[appKey(owner, repo)]
	delete(brokers, appKey(owner, repo))
	brokersMu.Unlock()
	if b != nil {
		_ = b.server.Close()
		b.closeTunnels()
	}
}

// hopByHopHeaders never cross a proxy; RFC 9110 §7.6.1.
var hopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// serve handles one outbound request from the app.
func (b *appBroker) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		b.tunnel(w, r)
		return
	}
	host, port := hostAndPort(r.Host)
	target := host + r.URL.RequestURI()
	if port != 443 {
		target = net.JoinHostPort(host, strconv.Itoa(port)) + r.URL.RequestURI()
	}
	// Only a plain path, as the policy will match it and the destination
	// will read it. An opaque request-URI ("x:@evil/…") would have been
	// pasted behind the allowed host and parsed as a different host; a
	// ".." segment or an encoded slash would pass one path here and reach
	// another there.
	if r.URL.Opaque != "" || !strings.HasPrefix(r.URL.Path, "/") || path.Clean(r.URL.Path) != r.URL.Path ||
		strings.Contains(strings.ToLower(r.URL.RawPath), "%2f") {
		b.audit(r.Method, target, http.StatusBadRequest, 0, "request path refused")
		http.Error(w, "the broker only accepts a plain path", http.StatusBadRequest)
		return
	}
	// The company's block list first, above the app's own policy and above
	// "open": a destination on it is refused for everyone (company/blocklist.go).
	if entry := blockedBy(Blocklist(), host, port); entry != "" {
		b.audit(r.Method, target, http.StatusForbidden, 0, "blocked for every app by the platform list ("+entry+")")
		http.Error(w, "the platform blocks "+host+" for every app ("+entry+"); it cannot be approved per app", http.StatusForbidden)
		return
	}
	// Policy is read per request, not captured at listener start, so an
	// admin's change applies to the next call rather than the next restart.
	if !b.allowed(r, host, port, r.Method, r.URL.Path) {
		b.audit(r.Method, target, http.StatusForbidden, 0, "refused by policy")
		http.Error(w, "the platform's outbound policy does not allow "+r.Method+" "+target+
			"; an administrator can approve it on the app's admin page", http.StatusForbidden)
		return
	}

	// Always https out. The traffic crosses a real network from here; an app
	// that genuinely needs plaintext http to an internal legacy box is a
	// decision an admin should have to make knowingly, not a default.
	outHost := host
	if port != 443 {
		outHost = net.JoinHostPort(host, strconv.Itoa(port))
	}
	outURL := (&url.URL{Scheme: "https", Host: outHost, Path: r.URL.Path, RawQuery: r.URL.RawQuery}).String()
	out, err := http.NewRequestWithContext(r.Context(), r.Method, outURL, r.Body)
	if err != nil {
		b.audit(r.Method, target, http.StatusBadGateway, 0, "bad request: "+err.Error())
		http.Error(w, "the broker could not build that request", http.StatusBadGateway)
		return
	}
	copyBrokerHeaders(out.Header, r.Header)

	client := &http.Client{
		Timeout: brokerRequestTimeout,
		// A redirect is handed back to the app, which may follow it with a
		// request of its own — through this same policy. Followed here, it
		// would go wherever the allowed host pointed, unchecked and unlogged.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(out)
	if err != nil {
		b.audit(r.Method, target, http.StatusBadGateway, 0, err.Error())
		http.Error(w, "the destination did not respond: "+host, http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	header := w.Header()
	for name, values := range resp.Header {
		for _, v := range values {
			header.Add(name, v)
		}
	}
	for _, h := range hopByHopHeaders {
		header.Del(h)
	}
	w.WriteHeader(resp.StatusCode)
	n, _ := io.Copy(w, resp.Body)
	b.audit(r.Method, target, resp.StatusCode, n, "")
}

// copyBrokerHeaders forwards the app's headers minus what must not cross.
func copyBrokerHeaders(dst, src http.Header) {
	for name, values := range src {
		if strings.EqualFold(name, "Host") {
			continue
		}
		skip := false
		for _, h := range hopByHopHeaders {
			if strings.EqualFold(name, h) {
				skip = true
				break
			}
		}
		if !skip {
			dst[name] = values
		}
	}
}

// allowed reports whether the app may make this call: by its own policy, or
// because outbound hosts need no approval right now, in which case the host
// is added to its allowlist as though an administrator had added it.
func (b *appBroker) allowed(r *http.Request, host string, port int, method, path string) bool {
	if outboundRuleFor(SettingsFor(b.owner, b.repo), host, port, method, path) {
		return true
	}
	grantor := freeOutboundGrantor(r.Context())
	if grantor == nil {
		return false
	}
	ruleHost := host
	if port != 443 {
		ruleHost = net.JoinHostPort(host, strconv.Itoa(port))
	}
	ruleMethod := method
	if method == http.MethodConnect {
		ruleMethod = outboundTCP
	}
	b.recordFreeOutbound(grantor, ruleHost, ruleMethod)
	return true
}

func (b *appBroker) recordFreeOutbound(grantor *user_model.User, host, method string) {
	key := strings.ToLower(host) + " " + method
	b.grantedMu.Lock()
	if b.granted[key] {
		b.grantedMu.Unlock()
		return
	}
	b.granted[key] = true
	b.grantedMu.Unlock()

	go func() {
		ctx := graceful.GetManager().ShutdownContext()
		err := SetAppNetworkPolicy(ctx, grantor, b.owner, b.repo,
			"allow outbound to "+host+" ("+method+"), used while outbound needed no approval", grantOutbound(host, method))
		if err != nil {
			log.Error("company: %s/%s: adding %s %s to the outbound allowlist: %v", b.owner, b.repo, method, host, err)
			b.grantedMu.Lock()
			delete(b.granted, key) // tried again on the next call
			b.grantedMu.Unlock()
			return
		}
		log.Info("company: %s/%s: outbound %s %s used without approval, now allowed", b.owner, b.repo, method, host)
	}()
}

// outboundRuleFor reports whether policy allows this call.
//
// Everything is matched, not just the host: "may read the employee list" and
// "may POST to the payroll endpoint" are different approvals, and the
// per-method, per-path grain is the thing a firewall cannot do and this can.
func outboundRuleFor(settings AppSettings, host string, port int, method, path string) bool {
	// A committed "open" does not stay open once the instance forbids it.
	// It falls through to the check below and, not being "broker", is
	// refused outright — nothing goes out. That is deliberate: the app was
	// approved for everything, never for a list, and with everything
	// withdrawn there is no list to fall back to (company/inbound_policy.go).
	if settings.Network.Mode == NetworkOpen && NetworkOpenAllowed() {
		return true
	}
	if settings.Network.Mode != NetworkBroker {
		return false
	}
	for _, rule := range settings.Network.Allow {
		ruleHost, rulePort := hostAndPort(rule.Host)
		if !strings.EqualFold(ruleHost, host) || rulePort != port {
			continue
		}
		if method == http.MethodConnect {
			// A raw connection carries whatever the app sends, so only a rule
			// granting exactly that opens one — never a GET-only approval.
			if containsFold(rule.Methods, outboundTCP) {
				return true
			}
			continue
		}
		if len(rule.Methods) > 0 && !containsFold(rule.Methods, method) {
			continue
		}
		if len(rule.Paths) > 0 && !pathAllowed(rule.Paths, path) {
			continue
		}
		return true
	}
	return false
}

func containsFold(list []string, want string) bool {
	for _, item := range list {
		if strings.EqualFold(item, want) {
			return true
		}
	}
	return false
}

// pathAllowed matches a path against the rule's patterns. A trailing "*"
// makes a prefix; anything else must match exactly. Matching is by segment
// boundary so "/api/v1*" does not quietly cover "/api/v1000".
func pathAllowed(patterns []string, path string) bool {
	for _, pattern := range patterns {
		if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
			if strings.HasPrefix(path, prefix) {
				return true
			}
			continue
		}
		if path == pattern {
			return true
		}
	}
	return false
}

// audit records one outbound call, allowed or not.
//
// Every call, because "did data leave, and where to" is the question this
// whole mode exists to answer after the fact — an audit trail with holes in
// it answers nothing. Written to the app's own log directory so it rotates
// with everything else and is read on the same admin screen.
func (b *appBroker) audit(method, target string, status int, bytes int64, note string) {
	if status == http.StatusForbidden || note == "request path refused" {
		RecordSecurityEvent(SecurityEvent{Kind: SecOutboundRefused, App: b.owner + "/" + b.repo, Detail: method + " " + target})
	}
	p := appPathsFor(b.owner, b.repo)
	f, err := openRotatingLog(p.logs, brokerLogName)
	if err != nil {
		log.Error("company: broker audit for %s/%s: %v", b.owner, b.repo, err)
		return
	}
	defer func() { _ = f.Close() }()
	line := fmt.Sprintf("%s %s %s -> %d (%d bytes)", time.Now().Format(logTimeLayout),
		method, target, status, bytes)
	if note != "" {
		line += " " + note
	}
	if _, err := f.WriteString(line + "\n"); err != nil {
		log.Error("company: broker audit for %s/%s: %v", b.owner, b.repo, err)
	}
}

// brokerLogName sits beside app.log and build.log.
const brokerLogName = "broker.log"
