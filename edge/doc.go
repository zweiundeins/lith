// Package edge is what the apps do at the request edge, before a handler runs
// and after it has written. It never touches the database: a session here is
// a cookie, and what a session holds is the app's to store through its writer.
//
// Where each piece comes from:
//
//	ClientIP, ClientKey  starbase: proxy headers count only from loopback or a Unix socket, X-Forwarded-For before X-Real-IP
//	BehindProxies        gofluence: proxies on other hosts or a container bridge, by prefix, X-Forwarded-For walked past them
//	NoProxies            2und1.ch: a server without a proxy, whose loopback peers are clients like any other
//	Sessions             starbase's cookie-only session, hyperlith's __Host-sid, 256-bit tokens
//	CSRF                 Go's CrossOriginProtection rules, strict on missing headers like hyperlith and starbase, kanban's Datastar-Request check
//	SecurityHeaders, CSP starbase's per-request nonce and sources, hyperlith's policy as data, kanban's other headers
//	Compress, Negotiate  starbase's GET and HEAD rule, kanban's Accept-Encoding parsing, and an Unwrap instead of a list of paths that bypass it
//	Static, Precompress  starbase's precompress package, content ETags with no-cache, kanban's hashed immutable URLs, and its and the template's assets version
//	Minify               lith's site, which minified its scripts and its CSS bundle with tdewolff/minify before naming them
//	BoundWrites, InFlight  lith's security scan of January 2027: an answer nobody reads, and requests whose bodies never arrive
//	Inherited            starbase's metrics socket: a listener that systemd holds, for a service without a network
//	Limiter              starbase's token bucket, swept as it goes, a clock step that resets and refills nothing, and a sliding window for five messages an hour
//	Health, Ready        liveness and readiness probes, with checks registered by the app
//	Recover, LogRequests starbase's and kanban's recoverer and request log, on slog
//	SlowLink             lith's site: the page's own measurement, Save-Data and Chromium's network hints
//	Upload, TooLarge     lith's v0.5.0 review and Libretto: an upload's deadline that moves while the body arrives at a minimum rate
//
// A chain, built from the inside out:
//
//	h := http.Handler(mux)
//	h = sessions.Handler(h)      // inside CSRF: a refused request gets no cookie
//	h = csrf.Handler(h)
//	h = security.Handler(h)
//	h = edge.Compress(h)
//	h = edge.Recover(log, h)     // around Compress: a panic drops the held body
//	h = edge.LogRequests(log, h) // around Recover: it logs the 500
//
// The server's handler is the mux that serves h, the probes and the static
// files. Its ReadTimeout bounds every request's body, on every route, read
// or not, and leaves streams alone: over HTTP/1.1 Go's server clears the
// read deadline once the body is in, or before the handler runs for a
// request without one, and over HTTP/2 the timeout is a timer per stream
// that does nothing once the body has ended. An upload's handler extends
// it with Upload.
//
// MaxHeaderBytes is 1 MB by default, which a few hundred requests turn into
// the whole memory of a small server.
//
//	srv := &http.Server{Handler: top, MaxHeaderBytes: 32 << 10, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute}
//	err := srv.Serve(edge.BoundWrites(ln, 0))
package edge
