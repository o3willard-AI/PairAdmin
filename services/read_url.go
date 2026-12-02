package services

import (
	"context"
	"fmt"

	"pairadmin/services/audit"
	"pairadmin/services/llm"
	"pairadmin/services/llm/filter"
)

// ReadURLResult is what the read_url tool returns to the chat pane
// (and through Wails to the frontend). Content has already passed the
// credential filter pipeline; FetchedBytes is the pre-extraction body size.
type ReadURLResult struct {
	URL          string `json:"url"`
	Content      string `json:"content"`
	FetchedBytes int    `json:"fetchedBytes"`
	Truncated    bool   `json:"truncated"`
	Insecure     bool   `json:"insecure"`
	ContentType  string `json:"contentType"`
	StatusCode   int    `json:"statusCode"`
}

// ReadURL implements the `read_url` tool the assistant can invoke: fetch a
// public URL and put its text content in the model's context.
//
// Pipeline (mirrors SendMessage):
//  1. Egress gate: the fetch is checked against the same policy bundle that
//     governs LLM calls (llm.EffectiveBundle) inside llm.ReadURL. A URL the
//     policy would block for an LLM call is blocked here too.
//  2. Scheme gate: https only by default; allowHTTP=true permits http and
//     the insecure flag is surfaced (and logged by the fetch layer).
//  3. Size cap, text-only content types, redirect cap, timeout — all
//     enforced in llm.ReadURL.
//  4. The extracted content MUST pass the credential filter pipeline
//     (ANSI + credential + custom patterns) before it is returned to the
//     model — a fetched page that embeds a key cannot leak it downstream.
//  5. The fetch is recorded in the audit log (event "read_url") with the
//     URL redacted through the same pipeline and byte/redaction counts.
//
// tabID identifies the originating tab (audit only; may be "").
func (s *LLMService) ReadURL(tabID, rawURL string, allowHTTP bool) (ReadURLResult, error) {
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	res, err := llm.ReadURL(ctx, rawURL, allowHTTP, llm.EffectiveBundle())
	if err != nil {
		if s.auditLogger != nil {
			s.auditLogger.Write(audit.AuditEntry{
				Event:      "read_url",
				SessionID:  s.sessionID,
				TerminalID: tabID,
				Content:    "refused: " + redactForAudit(rawURL),
			})
		}
		return ReadURLResult{}, err
	}

	// Credential-redaction posture: the fetched text was not written by us,
	// so it is exactly the surface that can carry an embedded credential.
	credFilter, err := filter.NewCredentialFilter()
	if err != nil {
		return ReadURLResult{}, fmt.Errorf("failed to initialize credential filter: %w", err)
	}
	filters := []filter.Filter{filter.NewANSIFilter(), credFilter}
	if customPipeline := customFilterPipeline(); customPipeline != nil {
		filters = append(filters, customPipeline)
	}
	pipeline := filter.NewPipeline(filters...)

	filtered, _ := pipeline.Apply(res.Content)

	if s.auditLogger != nil {
		auditURL := res.URL
		if auditURL == "" {
			auditURL = rawURL
		}
		auditURL, _ = pipeline.Apply(auditURL)
		s.auditLogger.Write(audit.AuditEntry{
			Event:        "read_url",
			SessionID:    s.sessionID,
			TerminalID:   tabID,
			Content:      auditURL,
			ContextLines: countLines(filtered),
			ContextBytes: len(res.Content),
			Redactions:   credFilter.MatchCounts(),
		})
	}

	return ReadURLResult{
		URL:          res.URL,
		Content:      filtered,
		FetchedBytes: res.FetchedBytes,
		Truncated:    res.Truncated,
		Insecure:     res.Insecure,
		ContentType:  res.ContentType,
		StatusCode:   res.StatusCode,
	}, nil
}

// redactForAudit applies the credential filter to a string bound for the
// audit log (a refused URL may itself embed a credential in any form).
func redactForAudit(s string) string {
	credFilter, err := filter.NewCredentialFilter()
	if err != nil {
		return s
	}
	filtered, _ := filter.NewPipeline(filter.NewANSIFilter(), credFilter).Apply(s)
	return filtered
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := 1
	for _, c := range s {
		if c == '\n' {
			n++
		}
	}
	return n
}
