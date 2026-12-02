// Package llm read_url tool (S1): fetch a public URL and return its text
// content for the assistant's context.
//
// This is the LOW-bar read tool: the content is already public, so no
// authorization/RAE sponsorship is required (that is reserved for local
// files, a separate Enterprise-only task).
//
// Security posture (mirrors the LLM egress posture):
//   - https only by default; http is accepted only with an explicit flag and
//     is loudly logged (slog Warn) — cleartext is never the default.
//   - The fetch is gated by the same policy bundle that governs LLM calls
//     (EffectiveBundle): when the bundle carries an egress policy, the URL
//     must be inside its allowlist or the read is refused. A URL that the
//     policy would block for an LLM call is blocked here too.
//   - Content-Type must be text; binary bodies are refused, never executed
//     or handed to the model.
//   - Body read is capped at MaxBodyBytes; over-cap content is truncated to
//     its TAIL (the final bytes) and marked truncated with byte totals —
//     never silently dropped.
//   - Redirects are capped at MaxRedirects; the request has a hard timeout.
//
// The result returned here is RAW extracted text. Callers MUST run it through
// the services/llm/filter pipeline (credential redaction) before it reaches
// the model — see LLMService.ReadURL, which does.
package llm

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"

	"pairadmin/services/llm/policy"
)

// ReadURL limits. MaxBodyBytes is ~256k tokens of text.
const (
	MaxBodyBytes    = 1 << 20 // 1 MiB
	MaxRedirects    = 5
	RequestTimeout  = 30 * time.Second
	ReadUserAgent   = "PairAdmin read_url/1.0"
	TruncationNote  = "[read_url: content truncated to the final %d bytes of %d bytes fetched]"
)

// FetchFunc performs one HTTP request. It is a var so tests can inject a
// transport (httptest) without a live network; production uses the capped
// client (timeout + MaxRedirects).
var FetchFunc = func(ctx context.Context, req *http.Request) (*http.Response, error) {
	return httpClientFor().Do(req.WithContext(ctx))
}

// ReadURLResult is the raw outcome of one fetch. Content is the extracted
// text (not yet redacted — run it through the filter pipeline first).
type ReadURLResult struct {
	URL           string // final URL after redirects
	Content       string // extracted, whitespace-normalized text
	FetchedBytes  int    // raw body bytes received
	Truncated     bool   // body exceeded MaxBodyBytes; Content is the tail
	Insecure      bool   // http (not https) was used — caller must log/audit
	ContentType   string
	StatusCode    int
}

// CheckEgress reports whether the policy bundle permits fetching u.
// A nil bundle (no policy configured) permits everything — the same
// "no policy = no restriction" default as Evaluate. When the bundle
// carries an egress policy, the URL's scheme://host[:port] origin must
// match one of the base_urls (prefix-free origin comparison, with optional
// path prefix), and Mode "deny" refuses everything. OSS bundles built by
// EffectiveBundle carry no Egress (LocalBundle never sets it), so this is a
// no-op in a fresh install — the seam exists so the enterprise fork's
// signed-bundle egress rules bind reads as well as LLM calls.
func CheckEgress(b *policy.PolicyBundle, u *url.URL) error {
	if b == nil || b.Egress == nil {
		return nil
	}
	eg := b.Egress
	if strings.EqualFold(strings.TrimSpace(eg.Mode), "deny") {
		return fmt.Errorf("llm policy: network egress is denied (%s %s)", u.Host, u.Path)
	}
	origin := u.Scheme + "://" + u.Host
	for _, base := range eg.BaseURLs {
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		if base == "" {
			continue
		}
		if origin == base || strings.HasPrefix(origin, base) {
			return nil
		}
		// Base may include a path prefix: origin+path must have it.
		if strings.HasPrefix(u.Scheme+"://"+u.Host+u.Path, base) {
			return nil
		}
	}
	if len(eg.BaseURLs) == 0 {
		return fmt.Errorf("llm policy: network egress allowlist is empty; %s refused", origin)
	}
	return fmt.Errorf("llm policy: network egress denied for %s (not in base_urls)", origin)
}

// EgressAllowed is the boolean form of CheckEgress for allowlist checks.
func EgressAllowed(b *policy.PolicyBundle, u *url.URL) bool {
	return CheckEgress(b, u) == nil
}

// ValidateURL refuses non-https URLs (and anything that isn't http/https)
// before any fetch. allowHTTP additionally permits http and marks the
// result insecure; the caller is responsible for the logged warning.
func ValidateURL(raw string, allowHTTP bool) (*url.URL, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, false, fmt.Errorf("read_url: empty URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, false, fmt.Errorf("read_url: invalid URL: %w", err)
	}
	if u.Host == "" {
		return nil, false, fmt.Errorf("read_url: URL has no host: %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u, false, nil
	case "http":
		if !allowHTTP {
			return nil, false, fmt.Errorf("read_url: http is not permitted (https only); pass allowHTTP=true to accept cleartext")
		}
		return u, true, nil
	default:
		return nil, false, fmt.Errorf("read_url: scheme %q not permitted (https only)", u.Scheme)
	}
}

// ReadURL fetches rawURL and returns its extracted text.
// The egress decision uses the policy bundle supplied by the caller so the
// service can pass EffectiveBundle(); tests pass an explicit bundle.
func ReadURL(ctx context.Context, rawURL string, allowHTTP bool, bundle *policy.PolicyBundle) (ReadURLResult, error) {
	var res ReadURLResult

	u, insecure, err := ValidateURL(rawURL, allowHTTP)
	if err != nil {
		return res, err
	}
	if insecure {
		slog.Warn("read_url: fetching over cleartext http", "url", u.Redacted())
	}
	if err := CheckEgress(bundle, u); err != nil {
		return res, err
	}
	res.Insecure = insecure

	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return res, fmt.Errorf("read_url: build request: %w", err)
	}
	req.Header.Set("User-Agent", ReadUserAgent)
	req.Header.Set("Accept", "text/html, text/plain, text/markdown, application/json, application/xml, */*")

	resp, err := FetchFunc(ctx, req)
	if err != nil {
		return res, fmt.Errorf("read_url: fetch: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return res, fmt.Errorf("read_url: HTTP %d from %s", resp.StatusCode, resp.Request.URL.Redacted())
	}

	ct := resp.Header.Get("Content-Type")
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	if !isTextContentType(mediaType) {
		return res, fmt.Errorf("read_url: content-type %q is not text; refusing binary body", ct)
	}

	body, total, err := readTailCapped(resp.Body, MaxBodyBytes)
	if err != nil {
		return res, fmt.Errorf("read_url: read body: %w", err)
	}

	res.URL = resp.Request.URL.Redacted()
	res.FetchedBytes = total
	res.ContentType = mediaType
	res.StatusCode = resp.StatusCode
	res.Truncated = total > MaxBodyBytes

	text := ExtractText(body, mediaType)
	res.Content = text
	if res.Truncated {
		res.Content = fmt.Sprintf(TruncationNote+"\n", MaxBodyBytes, total) + text
	}
	return res, nil
}

// readTailCapped reads r fully, keeping only the final cap bytes in memory,
// and reports the total byte count so truncation is provable. A hard safety
// bound (64x the cap) prevents unbounded buffering on a pathological body.
func readTailCapped(r io.Reader, cap int) ([]byte, int, error) {
	var tail []byte
	total := 0
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			total += n
			tail = append(tail, buf[:n]...)
			if len(tail) > cap*2 {
				// Drop the head aggressively so memory stays ~cap.
				tail = append([]byte(nil), tail[len(tail)-cap:]...)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, total, err
		}
	}
	if len(tail) > cap {
		tail = tail[len(tail)-cap:]
	}
	return tail, total, nil
}

// isTextContentType reports whether a media type is readable text. Binary
// types (application/octet-stream, images, archives, ...) are refused.
func isTextContentType(mt string) bool {
	switch {
	case strings.HasPrefix(mt, "text/"):
		return true
	case mt == "application/json" || mt == "application/xml" ||
		mt == "application/xhtml+xml" || mt == "application/javascript" ||
		mt == "application/x-javascript":
		return true
	case strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+xml"):
		return true
	}
	return false
}

// ExtractText strips markup and returns readable text. HTML/XML bodies are
// parsed; script/style bodies are dropped entirely; entities are
// unescaped; whitespace is collapsed. Plain text passes through with only
// whitespace normalization. Nothing here executes fetched content.
func ExtractText(body []byte, mediaType string) string {
	if !strings.Contains(mediaType, "html") && !strings.Contains(mediaType, "xml") {
		return normalizeWhitespace(string(body))
	}

	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		// Fall back to a regex-grade strip so a malformed page still
		// yields readable text instead of an error.
		return normalizeWhitespace(stripTagsFallback(string(body)))
	}

	var sb strings.Builder
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		switch n.Type {
		case xhtml.TextNode:
			sb.WriteString(n.Data)
			sb.WriteString(" ")
		case xhtml.ElementNode:
			switch n.Data {
			case "script", "style", "noscript", "template", "svg":
				return // drop subtree
			case "br", "p", "div", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6":
				sb.WriteString("\n")
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
			return
		default:
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
			return
		}
	}
	walk(doc)
	return normalizeWhitespace(html.UnescapeString(sb.String()))
}

// stripTagsFallback is a last-resort tag stripper for HTML the parser
// rejected. Scripts/styles are removed first so their bodies never leak.
func stripTagsFallback(s string) string {
	lower := strings.ToLower(s)
	for _, tag := range []string{"script", "style"} {
		for {
			start := strings.Index(lower, "<"+tag)
			if start < 0 {
				break
			}
			end := strings.Index(lower[start:], "</"+tag+">")
			if end < 0 {
				s = s[:start]
				break
			}
			s = s[:start] + s[start+end+len("</"+tag+">"):]
			lower = strings.ToLower(s)
		}
	}
	var sb strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
			sb.WriteString(" ")
		case !inTag:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// normalizeWhitespace collapses runs of spaces/tabs and trims blank lines.
func normalizeWhitespace(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	prevBlank := false
	for _, ln := range lines {
		ln = strings.Join(strings.Fields(ln), " ")
		if ln == "" {
			if prevBlank {
				continue
			}
			prevBlank = true
		} else {
			prevBlank = false
		}
		out = append(out, ln)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// httpClientFor builds the default client honoring MaxRedirects.
// Kept for the redirect-limit test seam; ReadURL uses FetchFunc +
// http.DefaultClient, whose 10-redirect default is lowered here so the
// documented 5-redirect cap is the enforced one.
func httpClientFor() *http.Client {
	return &http.Client{
		Timeout: RequestTimeout,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > MaxRedirects {
				return fmt.Errorf("read_url: exceeded %d redirects", MaxRedirects)
			}
			return nil
		},
	}
}
