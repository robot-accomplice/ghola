package transport

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"strings"

	fhttp "github.com/bogdanfinn/fhttp"
	fhttptrace "github.com/bogdanfinn/fhttp/httptrace"
	tlsclient "github.com/bogdanfinn/tls-client"
	tlsprofiles "github.com/bogdanfinn/tls-client/profiles"
	"github.com/robot-accomplice/ghola/internal/config"
	"github.com/robot-accomplice/ghola/internal/profile"
	"github.com/valyala/fasthttp"
)

// StreamMeta carries the response status line and the headers the download
// orchestrator needs, without materializing the body.
type StreamMeta struct {
	StatusCode    int
	ContentLength int64 // -1 when unknown
	AcceptRanges  bool
	LastModified  string
	Disposition   string // Content-Disposition
	ContentRange  string // Content-Range, "" when absent
	Location      string // Location, "" when absent
	RetryAfter    string // Retry-After, "" when absent
	ETag          string // ETag, "" when absent
	// ContentEncoding is the Content-Encoding header: the codings that
	// --compressed removes. "" when absent.
	ContentEncoding string
	// SetCookies holds each Set-Cookie header, for the cookie jar.
	SetCookies []string
	// StatusLine and Header are the whole response head, for
	// --save-headers. The network stacks set them.
	StatusLine string
	Header     http.Header
}

// HeaderBlock returns the response head as curl -D writes it: the status
// line, the headers, and an empty line. The stacks do not keep the order
// of the headers, so they are sorted.
func (m StreamMeta) HeaderBlock() []byte {
	var b strings.Builder
	b.WriteString(m.StatusLine + "\r\n")
	names := make([]string, 0, len(m.Header))
	for name := range m.Header {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, v := range m.Header[name] {
			b.WriteString(name + ": " + v + "\r\n")
		}
	}
	b.WriteString("\r\n")
	return []byte(b.String())
}

// statusLine is "HTTP/1.1 200 OK", or "HTTP/2 200 OK" as curl writes it.
func statusLine(proto, status string) string {
	return strings.TrimSuffix(proto, ".0") + " " + status
}

// NewStreamMeta builds the StreamMeta of a response. Both stacks call it
// with their own header lookup (net/http and fhttp have different Header
// types), so a new field reaches both. Test fakes call it too, so they
// cannot drift from the real stacks.
func NewStreamMeta(status int, length int64, header func(string) string, setCookies []string) StreamMeta {
	return StreamMeta{
		StatusCode:      status,
		ContentLength:   length, // -1 when unknown, per net/http
		AcceptRanges:    strings.EqualFold(header("Accept-Ranges"), "bytes"),
		LastModified:    header("Last-Modified"),
		Disposition:     header("Content-Disposition"),
		ContentRange:    header("Content-Range"),
		Location:        header("Location"),
		RetryAfter:      header("Retry-After"),
		ETag:            header("ETag"),
		ContentEncoding: header("Content-Encoding"),
		SetCookies:      setCookies,
	}
}

// HeaderChecker is implemented by a sink that must see the response headers
// before it accepts the first body byte. A download sink uses it to refuse a
// response that does not match the requested byte range, so that no byte of
// a wrong response reaches the file.
type HeaderChecker interface {
	CheckHeaders(meta StreamMeta) error
}

// CopyBody runs sink's HeaderChecker (when sink has one) and then copies body
// to sink. When the check fails, CopyBody writes nothing and returns the
// check error. Every Stream implementation calls it.
func CopyBody(sink io.Writer, meta StreamMeta, body io.Reader) error {
	if c, ok := sink.(HeaderChecker); ok {
		if err := c.CheckHeaders(meta); err != nil {
			return err
		}
	}
	_, err := io.Copy(sink, body)
	return err
}

// Transport performs a request using the selected runtime backend.
type Transport interface {
	Do(ctx context.Context, req *fasthttp.Request, rsp *fasthttp.Response) error
	// Stream sends req and copies the response body to sink without buffering
	// it in memory. It does NOT follow redirects; callers handle 3xx via the
	// returned StreamMeta. The caller owns sink.
	Stream(ctx context.Context, req *fasthttp.Request, sink io.Writer) (StreamMeta, error)
	Name() string
}

// simpleTransport serves requests without impersonation. Do and Stream use
// the same net/http client, so an option reaches both or neither.
type simpleTransport struct {
	httpClient *http.Client
	name       string
	limits     limits
}

type tlsClientTransport struct {
	// only3 refuses an answer that is not HTTP/3 (--http 3-only).
	only3    bool
	client   tlsclient.HttpClient
	name     string
	limits   limits
	envProxy bool // no --proxy: take the proxy from the environment per request
	// socksClient serves a request whose environment proxy is SOCKS. A
	// tls-client takes a proxy URL or a dial function, not both, so the
	// shared SOCKS dialer needs a client of its own. nil without envProxy.
	socksClient tlsclient.HttpClient
	// rulesDirect: --resolve, --connect-to or --ip are set without --proxy.
	// The main client then dials with the rules (and SOCKS from the
	// environment), and an HTTP proxy from the environment is refused.
	rulesDirect bool
	bypass      *string // --proxy-bypass; nil reads no_proxy
}

// buildTLSConfig assembles a *tls.Config from the TLS-related options, or
// returns nil when none are set (use the transport default). -k disables
// verification; --cacert pins a custom CA; --cert/--key add a client cert.
func buildTLSConfig(opts *config.Options) (*tls.Config, error) {
	st := opts.Stealth
	if !st.Insecure && st.CACert == "" && st.ClientCert == "" && !hasTLSOptions(st) {
		return nil, nil
	}
	cfg := &tls.Config{InsecureSkipVerify: st.Insecure} //nolint:gosec // opt-in via -k
	if err := setTLSVersions(cfg, st.TLSMin, st.TLSMax); err != nil {
		return nil, err
	}
	pool, err := caPool(st.CACert, st.CADir)
	if err != nil {
		return nil, err
	}
	cfg.RootCAs = pool
	if cfg.VerifyConnection, err = connectionChecks(st); err != nil {
		return nil, err
	}
	if cfg.CipherSuites, err = cipherSuites(st.Ciphers); err != nil {
		return nil, err
	}
	if st.ClientCert != "" {
		cert, err := loadClientCert(st)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// New constructs the current transport backend.
func New(opts *config.Options, selectedProxy string) (Transport, error) {
	tr, err := newNetwork(opts, selectedProxy)
	if err != nil {
		return nil, err
	}
	t := protocolTransport{network: tr, opts: opts, proxy: selectedProxy}
	if opts.HSTS != "" {
		if t.hsts, err = loadHSTS(opts.HSTS); err != nil {
			return nil, err
		}
	}
	if opts.AltSvc != "" {
		if t.altsvc, err = loadAltSvc(opts.AltSvc); err != nil {
			return nil, err
		}
		if t.h3, err = newH3Network(opts, selectedProxy); err != nil {
			return nil, err
		}
	}
	if out := opts.Output.WARCOut; out != nil {
		t.warc = warcFor(out, config.Version)
	}
	if out := opts.Output.TraceOut; out != nil {
		t.trace = &tracer{w: out, ascii: opts.Output.TraceASCII, times: opts.Output.TraceTime}
	}
	if selectedProxy != "" {
		// A host in --proxy-bypass, or else in no_proxy, goes direct, also
		// after a redirect, as in curl. That host meets no proxy, so the
		// --proxy-tls-* options do not apply to it.
		direct := *opts
		direct.ProxyCfg.TLS = config.StealthOptions{}
		if t.direct, err = newNetwork(&direct, ""); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// newH3Network builds the HTTP/3 stack that --alt-svc sends an origin to
// when the cache holds an h3 entry for it: the --impersonate stack with
// HTTP/3, for a profile that has it. It is nil when there is no such
// stack: the default stack has no HTTP/3, HTTP/3 does not go through a
// proxy, and with --http3 every request uses HTTP/3 already.
func newH3Network(opts *config.Options, selectedProxy string) (Transport, error) {
	name := strings.TrimSpace(opts.Stealth.Impersonate)
	if name == "" || selectedProxy != "" || opts.Stealth.HTTP3 {
		return nil, nil
	}
	if len(opts.Stealth.Pins) > 0 || opts.Stealth.CRL != "" {
		return nil, nil // HTTP/3 does not check them: stay on TCP
	}
	if p, err := profile.Resolve(name); err != nil || !p.SupportsHTTP3 {
		return nil, nil //nolint:nilerr // newNetwork reports a bad profile
	}
	if rules, err := newNetRules(opts.Net); err != nil || rules != nil || hasLocalOptions(opts.Net) {
		return nil, nil //nolint:nilerr // HTTP/3 does not use these dial options; newNetwork reports a bad rule
	}
	h3 := *opts
	h3.Stealth.HTTP3 = true
	return newTLSClientTransport(&h3, "")
}

// newNetwork builds the network transport: tls-client with --impersonate,
// else net/http.
func newNetwork(opts *config.Options, selectedProxy string) (Transport, error) {
	if strings.TrimSpace(opts.Stealth.Impersonate) != "" {
		return newTLSClientTransport(opts, selectedProxy)
	}
	if opts.Stealth.HTTP3 {
		return nil, fmt.Errorf("--http 3 needs --impersonate: the default stack has no HTTP/3")
	}

	tlsCfg, err := buildTLSConfig(opts)
	if err != nil {
		return nil, err
	}

	// net/http streams resp.Body whatever the Content-Length. fasthttp's
	// client read a body with a known length into memory, which caused the
	// v0.6.0 large-download OOM, and it was removed for decision D3.
	plan, err := newDialPlan(opts, true) // --connect-to, --resolve, --ip, --doh, --interface, --local-port, --unix-socket
	if err != nil {
		return nil, err
	}
	base := plan.direct
	envTLS := &envProxyTLS{st: opts.ProxyCfg.TLS}
	httpTransport := &http.Transport{
		TLSClientConfig:   tlsCfg,
		ForceAttemptHTTP2: true,
		// Never auto-negotiate/transparently decompress: downloads must be
		// byte-exact, and --compressed is handled explicitly by the caller.
		DisableCompression: true,
		Proxy:              envTLS.proxy(httpProxyFromEnv(opts.ProxyCfg.Bypass)),
		// With no --proxy, a SOCKS proxy from the environment goes through
		// the shared SOCKS dialer. --proxy replaces both below.
		DialContext:            envTLS.dial(envDialer(plan, opts.ProxyCfg.Bypass)),
		MaxResponseHeaderBytes: maxHeaderBytes(opts.Resilience.BufferSize),
	}
	httpTransport.Protocols = httpProtocols(opts.Stealth.HTTPVersion)
	if err := useFixedProxy(httpTransport, selectedProxy, opts.ProxyCfg.TLS, plan); err != nil {
		return nil, err
	}
	if err := useECH(httpTransport, opts, base); err != nil {
		return nil, err
	}
	httpClient := &http.Client{
		Transport: httpTransport,
		// Do NOT follow redirects; the download orchestrator inspects 3xx and
		// resolves the target itself (probe/resolveTarget).
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	return &simpleTransport{
		httpClient: httpClient,
		name:       "net/http",
		limits:     newLimits(opts.Resilience),
	}, nil
}

// httpProtocols maps --http to the protocols of net/http. nil keeps the
// default: HTTP/1.1, and HTTP/2 over TLS (--http auto and 2). 2-prior sends
// HTTP/2 without an upgrade: h2c on http://, and only h2 on https://.
func httpProtocols(version string) *http.Protocols {
	p := new(http.Protocols)
	switch version {
	case "1.1":
		p.SetHTTP1(true)
	case "2-prior":
		p.SetHTTP2(true)
		p.SetUnencryptedHTTP2(true)
	default:
		return nil
	}
	return p
}

// useFixedProxy sets --proxy on the net/http transport: SOCKS through the
// shared dialer, and an https proxy with the --proxy-tls-* options
// through proxyTLSDial. The environment then does not apply.
func useFixedProxy(tr *http.Transport, selectedProxy string, proxyTLS config.StealthOptions, plan *dialPlan) error {
	base := plan.direct
	if selectedProxy == "" {
		if hasProxyTLS(proxyTLS) {
			return fmt.Errorf("the --proxy-tls-* options need an https:// --proxy")
		}
		return nil
	}
	proxyURL, err := url.Parse(selectedProxy)
	if err != nil {
		return fmt.Errorf("parse proxy url: %w", err)
	}
	tr.Proxy, tr.DialContext = http.ProxyURL(proxyURL), base
	switch {
	case isSOCKS(proxyURL):
		tr.Proxy, tr.DialContext = nil, socksDialer(proxyURL, plan)
	case strings.EqualFold(proxyURL.Scheme, "https"):
		// Always our own TLS to the proxy, with the --proxy-tls-* options
		// only: net/http would use the server's -k and --tls-ca for it.
		if tr.DialContext, err = proxyTLSDial(proxyURL, proxyTLS, base); err != nil {
			return err
		}
		plain := *proxyURL
		plain.Scheme = "http" // the dial function adds the TLS
		tr.Proxy = http.ProxyURL(&plain)
	case hasProxyTLS(proxyTLS):
		return fmt.Errorf("the --proxy-tls-* options need an https:// --proxy, not %s://", proxyURL.Scheme)
	}
	return nil
}

// maxHeaderBytes is the response header limit. --buffer-size can raise
// net/http's default limit (1 MiB) but not lower it. Its v0 default (4096)
// came from fasthttp's read buffer, which made larger headers fail.
func maxHeaderBytes(bufferSize int) int64 {
	if bufferSize > http.DefaultMaxHeaderBytes {
		return int64(bufferSize)
	}
	return http.DefaultMaxHeaderBytes
}

// tlsClientProfile returns the tls-client profile of --impersonate, and
// refuses the options that the profile cannot take.
func tlsClientProfile(opts *config.Options) (tlsprofiles.ClientProfile, error) {
	activeProfile, err := profile.Resolve(opts.Stealth.Impersonate)
	if err != nil {
		return tlsprofiles.ClientProfile{}, err
	}
	if opts.Stealth.HTTP3 && !activeProfile.SupportsHTTP3 {
		return tlsprofiles.ClientProfile{}, fmt.Errorf("profile %q does not support http3 in the pure-Go backend", activeProfile.Name)
	}
	mappedProfile, ok := tlsprofiles.MappedTLSClients[activeProfile.TLSClientProfileName()]
	if !ok {
		return tlsprofiles.ClientProfile{}, fmt.Errorf("no tls-client profile mapping for %q", activeProfile.Name)
	}
	if err := impersonateRefused(opts); err != nil {
		return tlsprofiles.ClientProfile{}, err
	}
	return mappedProfile, nil
}

// tlsClientProtocols are the tls-client options of --http.
func tlsClientProtocols(opts *config.Options) ([]tlsclient.HttpClientOption, error) {
	var options []tlsclient.HttpClientOption
	if opts.Stealth.HTTP3 {
		// Without racing, tls-client takes the protocol from the ALPN of
		// the TCP handshake, which is never h3: the race opens QUIC too.
		options = append(options, tlsclient.WithProtocolRacing())
	} else {
		options = append(options, tlsclient.WithDisableHttp3())
	}
	switch opts.Stealth.HTTPVersion {
	case "1.1":
		options = append(options, tlsclient.WithForceHttp1())
	case "2-prior":
		return nil, fmt.Errorf("--http 2-prior does not work with --impersonate: a browser does not send HTTP/2 without TLS")
	}
	return options, nil
}

func newTLSClientTransport(opts *config.Options, selectedProxy string) (Transport, error) {
	mappedProfile, err := tlsClientProfile(opts)
	if err != nil {
		return nil, err
	}
	options := []tlsclient.HttpClientOption{
		tlsclient.WithClientProfile(mappedProfile),
		tlsclient.WithNotFollowRedirects(),
		tlsclient.WithRandomTLSExtensionOrder(),
	}
	if opts.Stealth.Insecure {
		options = append(options, tlsclient.WithInsecureSkipVerify())
	}
	tlsOptions, transportOptions, err := impersonateTLS(opts.Stealth)
	if err != nil {
		return nil, err
	}
	options = append(options, tlsOptions...)
	options = append(options, tlsclient.WithTransportOptions(transportOptions))
	if opts.Resilience.Timeout > 0 {
		options = append(options, tlsclient.WithTimeoutMilliseconds(opts.Resilience.Timeout))
	}
	plan, err := newDialPlan(opts, true) // --connect-to, --resolve, --ip, --doh, --interface, --local-port, --unix-socket
	if err != nil {
		return nil, err
	}
	// The rules and the local options need ghola's dial function.
	custom := plan.rules != nil || hasLocalOptions(opts.Net)
	if custom && opts.Stealth.HTTP3 {
		// QUIC dials UDP itself, past ghola's dial function.
		return nil, config.BadOptionf("--http 3 does not work with --resolve, --connect-to, --ip, --interface, --local-port or --unix-socket: HTTP/3 does not use their dial")
	}
	dialOpt, err := tlsClientDial(selectedProxy, plan, custom, opts.ProxyCfg.Bypass)
	if err != nil {
		return nil, err
	}
	if dialOpt != nil {
		options = append(options, dialOpt)
	}
	protocols, err := tlsClientProtocols(opts)
	if err != nil {
		return nil, err
	}
	options = append(options, protocols...)

	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), options...)
	if err != nil {
		return nil, err
	}
	t := &tlsClientTransport{
		client:      client,
		name:        "tls-client",
		limits:      newLimits(opts.Resilience),
		envProxy:    selectedProxy == "",
		bypass:      opts.ProxyCfg.Bypass,
		rulesDirect: selectedProxy == "" && custom,
		only3:       opts.Stealth.HTTPVersion == "3-only",
	}
	if t.envProxy && !t.rulesDirect {
		socksOptions := append(options[:len(options):len(options)], tlsclient.WithDialContext(envDialer(plan, opts.ProxyCfg.Bypass)))
		if t.socksClient, err = tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), socksOptions...); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// tlsClientDial returns the tls-client option for the proxy and the dial
// function, or nil for tls-client's own dialer.
func tlsClientDial(selectedProxy string, plan *dialPlan, custom bool, bypass *string) (tlsclient.HttpClientOption, error) {
	if selectedProxy == "" {
		if !custom {
			return nil, nil
		}
		// The rules need ghola's dial function, so this client cannot take
		// an HTTP proxy from the environment: clientFor refuses one.
		return tlsclient.WithDialContext(envDialer(plan, bypass)), nil
	}
	proxyURL, err := url.Parse(selectedProxy)
	if err != nil {
		return nil, fmt.Errorf("parse proxy url: %w", err)
	}
	switch {
	case isSOCKS(proxyURL):
		// tls-client has no local-DNS socks5 and runs its own SOCKS4; the
		// shared dialer gives both stacks the same SOCKS behaviour.
		return tlsclient.WithDialContext(socksDialer(proxyURL, plan)), nil
	case custom:
		return nil, ErrRulesNeedDirect
	default:
		return tlsclient.WithProxyUrl(selectedProxy), nil
	}
}

func (t *simpleTransport) Do(ctx context.Context, req *fasthttp.Request, rsp *fasthttp.Response) error {
	resp, w, err := t.send(ctx, req)
	if err != nil {
		return err
	}
	fillResponse(ctx, rsp, resp.StatusCode, resp.Header, w.body(resp.Body), resp.ContentLength)
	return nil
}

// send sends req under the curl limits (--connect-timeout, --speed-limit).
// The caller must pass resp.Body through w.body.
func (t *simpleTransport) send(ctx context.Context, req *fasthttp.Request) (*http.Response, *watch, error) {
	ctx, w := t.limits.start(ctx)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { w.gotConn() }})
	httpReq, err := newHTTPRequest(ctx, req)
	if err != nil {
		return nil, nil, w.fail(err)
	}
	httpReq = httpReq.WithContext(withTarget(httpReq.Context(), httpReq.URL))
	resp, err := t.httpClient.Do(httpReq)
	if err != nil {
		return nil, nil, w.fail(err)
	}
	return resp, w, nil
}

func (t *simpleTransport) Name() string {
	return t.name
}

// newHTTPRequest converts req to a net/http request.
func newHTTPRequest(ctx context.Context, req *fasthttp.Request) (*http.Request, error) {
	var body io.Reader
	if b := req.Body(); len(b) > 0 {
		body = bytes.NewReader(b)
	}
	httpReq, err := http.NewRequestWithContext(ctx, string(req.Header.Method()), req.URI().String(), body)
	if err != nil {
		return nil, err
	}
	applyRequestTarget(ctx, httpReq.URL)
	for key, value := range req.Header.All() {
		name := string(key)
		val := string(value)
		// Host must be set on the request struct, not the header map; skip
		// Content-Length (net/http computes it from the body).
		switch {
		case strings.EqualFold(name, "Host"):
			httpReq.Host = val
		case strings.EqualFold(name, "Content-Length"):
			// let net/http set it
		default:
			httpReq.Header.Add(name, val)
		}
	}
	noEngineUserAgent(httpReq.Header)
	return httpReq, nil
}

// noEngineUserAgent stops net/http and fhttp from sending their own
// User-Agent (Go-http-client) when the request has none. ghola sets a
// User-Agent on every request, so a missing one was removed with
// -H "User-Agent:" (audit finding M7). With the header present and empty,
// net/http and fhttp over HTTP/2 send no User-Agent. fhttp over HTTP/1
// sends an empty "User-Agent:" line: no value, so no library name. An empty
// slice would remove that line too, but fhttp's HTTP/2 encoder reads
// Values[0] and would panic.
func noEngineUserAgent[H ~map[string][]string](h H) {
	if _, ok := h["User-Agent"]; !ok {
		h["User-Agent"] = []string{""}
	}
}

// fillResponse copies a net/http or fhttp response into rsp. It does not
// read the body: rsp gets it as a body stream, so a large body never has to
// fit in memory (audit finding M2). fasthttp closes the stream when rsp is
// reset or released. contentLength is -1 when unknown.
//
// The stream is set before the headers: a Content-Length header from the
// server then replaces the length. tls-client reports -1 even when the
// server sent the header.
func fillResponse(ctx context.Context, rsp *fasthttp.Response, status int, header map[string][]string, body io.ReadCloser, contentLength int64) {
	if tr, ok := ctx.Value(tracerKey{}).(*tracer); ok {
		body = tracedBody{tr.reader(body), body} // --trace sees the body as ghola reads it
	}
	rsp.SetStatusCode(status)
	rsp.SetBodyStream(body, int(contentLength))
	for key, values := range header {
		if key == fhttp.HeaderOrderKey || key == fhttp.PHeaderOrderKey {
			continue
		}
		for _, value := range values {
			rsp.Header.Add(key, value)
		}
	}
}

func (t *simpleTransport) Stream(ctx context.Context, req *fasthttp.Request, sink io.Writer) (StreamMeta, error) {
	resp, w, err := t.send(ctx, req)
	if err != nil {
		return StreamMeta{}, err
	}
	body := w.body(resp.Body)
	defer body.Close()

	meta := NewStreamMeta(resp.StatusCode, resp.ContentLength, resp.Header.Get, resp.Header.Values("Set-Cookie"))
	meta.StatusLine, meta.Header = statusLine(resp.Proto, resp.Status), resp.Header
	return meta, CopyBody(sink, meta, body)
}

func (t *tlsClientTransport) Do(ctx context.Context, req *fasthttp.Request, rsp *fasthttp.Response) error {
	httpResp, w, err := t.send(ctx, req, orderedHeaders)
	if err != nil {
		return err
	}
	fillResponse(ctx, rsp, httpResp.StatusCode, httpResp.Header, w.body(httpResp.Body), httpResp.ContentLength)
	return nil
}

// orderedHeaders copies req's headers to httpReq in req's order, so the
// header order matches the browser profile.
func orderedHeaders(httpReq *fhttp.Request, req *fasthttp.Request) {
	headerOrder := make([]string, 0, 16)
	httpReq.Header = make(fhttp.Header)
	for key, value := range req.Header.All() {
		headerName := string(key)
		lower := strings.ToLower(headerName)
		if _, repeated := httpReq.Header[fhttp.CanonicalHeaderKey(headerName)]; !repeated {
			headerOrder = append(headerOrder, lower)
		}
		httpReq.Header.Add(headerName, string(value)) // a repeated -H keeps each value
	}
	noEngineUserAgent(httpReq.Header)
	if len(headerOrder) > 0 {
		httpReq.Header[fhttp.HeaderOrderKey] = headerOrder
		httpReq.Header[fhttp.PHeaderOrderKey] = []string{":method", ":authority", ":scheme", ":path"}
	}
}

// plainHeaders copies req's headers to httpReq without an order.
func plainHeaders(httpReq *fhttp.Request, req *fasthttp.Request) {
	httpReq.Header = make(fhttp.Header)
	for key, value := range req.Header.All() {
		httpReq.Header.Add(string(key), string(value)) // a repeated -H keeps each value
	}
	noEngineUserAgent(httpReq.Header)
}

// send sends req under the curl limits (--connect-timeout, --speed-limit).
// The caller must pass httpResp.Body through w.body.
func (t *tlsClientTransport) send(ctx context.Context, req *fasthttp.Request, setHeaders func(*fhttp.Request, *fasthttp.Request)) (*fhttp.Response, *watch, error) {
	ctx, w := t.limits.start(ctx)
	ctx = fhttptrace.WithClientTrace(ctx, &fhttptrace.ClientTrace{GotConn: func(fhttptrace.GotConnInfo) { w.gotConn() }})
	httpReq, err := fhttp.NewRequestWithContext(ctx, string(req.Header.Method()), req.URI().String(), bytes.NewReader(req.Body()))
	if err != nil {
		return nil, nil, w.fail(err)
	}
	applyRequestTarget(ctx, httpReq.URL)
	setHeaders(httpReq, req)
	httpReq = httpReq.WithContext(withTarget(httpReq.Context(), httpReq.URL))
	client, err := t.clientFor(httpReq)
	if err != nil {
		return nil, nil, w.fail(err)
	}
	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, nil, w.fail(err)
	}
	if t.only3 && httpResp.ProtoMajor != 3 {
		httpResp.Body.Close()
		return nil, nil, w.fail(fmt.Errorf("--http 3-only: the server answered over %s, not HTTP/3", httpResp.Proto))
	}
	return httpResp, w, nil
}

// clientFor returns the client for req. With no --proxy, it takes the
// proxy from the environment for req, as net/http does per request
// (tls-client reads no proxy variables itself): a SOCKS proxy goes through
// socksClient, and an HTTP proxy is set on the main client.
func (t *tlsClientTransport) clientFor(req *fhttp.Request) (tlsclient.HttpClient, error) {
	if !t.envProxy {
		return t.client, nil
	}
	if t.rulesDirect {
		if p, err := proxyFromEnv(req.URL, t.bypass); err != nil || (p != nil && !isSOCKS(p)) {
			return nil, errors.Join(ErrRulesNeedDirect, err)
		}
		return t.client, nil
	}
	if p, err := envSOCKS(req.Context(), t.bypass); err != nil || p != nil {
		return t.socksClient, err
	}
	p, err := proxyFromEnv(req.URL, t.bypass)
	if err != nil {
		return nil, err
	}
	want := ""
	if p != nil {
		want = p.String()
	}
	if want != t.client.GetProxy() {
		if err := t.client.SetProxy(want); err != nil {
			return nil, err
		}
	}
	return t.client, nil
}

func (t *tlsClientTransport) Name() string {
	return t.name
}

func (t *tlsClientTransport) Stream(ctx context.Context, req *fasthttp.Request, sink io.Writer) (StreamMeta, error) {
	httpResp, w, err := t.send(ctx, req, plainHeaders)
	if err != nil {
		return StreamMeta{}, err
	}
	body := w.body(httpResp.Body)
	defer body.Close()

	meta := NewStreamMeta(httpResp.StatusCode, httpResp.ContentLength, httpResp.Header.Get, httpResp.Header.Values("Set-Cookie"))
	meta.StatusLine, meta.Header = statusLine(httpResp.Proto, httpResp.Status), http.Header(httpResp.Header)
	return meta, CopyBody(sink, meta, body)
}

// ReadBody reads a streamed body into rsp's buffer and returns it. Use it,
// not rsp.Body(), when the whole body is needed: on a read error, Body()
// puts the error text in place of the body and reports nothing.
func ReadBody(rsp *fasthttp.Response) ([]byte, error) {
	stream := rsp.BodyStream()
	if stream == nil {
		return rsp.Body(), nil
	}
	b, err := io.ReadAll(stream)
	_ = rsp.CloseBodyStream()
	if err != nil {
		return nil, err
	}
	rsp.SetBody(b)
	return b, nil
}

// DecodeGzip returns a reader that decodes r when r starts with the gzip
// magic bytes (0x1f 0x8b). Otherwise it returns r's bytes unchanged, so a
// server that ignores Accept-Encoding never corrupts the output.
func DecodeGzip(r io.Reader) (io.Reader, error) {
	br := bufio.NewReader(r)
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		return gzip.NewReader(br)
	}
	return br, nil
}
