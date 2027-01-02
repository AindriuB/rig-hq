// Package client is the relay's HTTP client for POST /v1/events.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
)

// TokenSource supplies the bearer token.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Refresher is optional on a TokenSource: it obtains a fresh token after a 401.
type Refresher interface {
	Refresh(ctx context.Context) error
}

// Source identifies the sending clone and workflow.
type Source struct {
	WorkflowChecks            []workflowcheck.Observation
	ReviewHeads               []reviewhead.Observation
	Repo, Clone, WorkflowName string
	WorkflowVersion           int
	// Environment labels the machine; empty means no label and the member is omitted.
	Environment string
	// Definition is the encoded workflow definition, embedded verbatim as raw
	// JSON; nil means the member is omitted.
	Definition json.RawMessage
}

// Item is one event; an empty Task is a repo note. Event is sent untouched.
type Item struct {
	Task  string
	Event json.RawMessage
}

// Range is an inclusive run of missing sequence numbers.
type Range struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// Gap lists the missing ranges of one log.
type Gap struct {
	Repo    string  `json:"repo"`
	Task    string  `json:"task"`
	Missing []Range `json:"missing"`
}

// Result is the server's answer to an accepted batch.
type Result struct {
	Accepted      int   `json:"accepted"`
	Duplicates    int   `json:"duplicates"`
	Gaps          []Gap `json:"gaps"`
	GapsTruncated bool  `json:"gapsTruncated,omitempty"`
}

// Class says what the loop should do about an error.
type Class int

const (
	// Retryable: try again later (429, 5xx, transport).
	Retryable Class = iota
	// Rejected: the request is wrong; retrying it unchanged will not help.
	Rejected
	// Unauthorized: re-authenticate.
	Unauthorized
	// Held: the gate refused; nothing was sent.
	Held
	// Forbidden: the login is fine but has no access to the repo.
	Forbidden
)

func (c Class) String() string {
	switch c {
	case Retryable:
		return "retryable"
	case Rejected:
		return "rejected"
	case Unauthorized:
		return "unauthorized"
	case Held:
		return "held"
	case Forbidden:
		return "forbidden"
	}
	return "unknown"
}

// EventError is one invalid event reported by INVALID_EVENTS.
type EventError struct {
	Index             int `json:"index"`
	ID, Field, Reason string
}

// Error is every failure Post returns.
type Error struct {
	Class      Class
	Status     int
	Code       string
	Detail     string
	RetryAfter time.Duration
	Events     []EventError
	// Cause is the token source's error, if that is why there was no token.
	// Error leaves it out.
	Cause error
}

// Unwrap returns the token source's error.
func (e *Error) Unwrap() error { return e.Cause }

func (e *Error) Error() string {
	s := fmt.Sprintf("relay ingest %s", e.Class)
	if e.Status != 0 {
		s += fmt.Sprintf(": status %d", e.Status)
	}
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	return s
}

// Client posts batches to a relay server.
type Client struct {
	BaseURL   string
	HTTP      *http.Client
	Tokens    TokenSource
	UserAgent string
	// Gate is asked before each attempt and its token fetch. The repo key it
	// returns is sent in place of the caller's. Nil sends as asked.
	Gate func(context.Context) (repoKey string, err error)
}

const maxResponse = 1 << 20

// maxRetryAfter caps a server-supplied Retry-After.
const maxRetryAfter = 5 * time.Minute

// ask runs the gate; a refusal is a Held error.
func (c *Client) ask(ctx context.Context) (string, error) {
	key, err := c.Gate(ctx)
	if err != nil {
		// A gate cut short by ctx refused nothing: nothing is sent, but the repo is not held.
		if cut := ctx.Err(); cut != nil {
			return "", &Error{Class: Retryable, Detail: "gate cut short", Cause: cut}
		}
		return "", &Error{Class: Held, Detail: "held by the gate", Cause: err}
	}
	return key, nil
}

// redact hides tok in msg; an empty token has nothing to hide.
func redact(msg, tok string) string {
	if tok == "" {
		return msg
	}
	return strings.ReplaceAll(msg, tok, "[redacted]")
}

// Post sends items as one batch, splitting on 413 and refreshing once on 401.
func (c *Client) Post(ctx context.Context, src Source, items []Item) (Result, error) {
	refreshed := false
	return c.post(ctx, src, items, &refreshed)
}

func (c *Client) post(ctx context.Context, src Source, items []Item, refreshed *bool) (Result, error) {
	for {
		res, err := c.once(ctx, src, items)
		e, ok := err.(*Error)
		if !ok {
			return res, err
		}
		switch {
		case e.Status == http.StatusRequestEntityTooLarge:
			if len(items) <= 1 {
				e.Class = Rejected
				return Result{}, e
			}
			mid := len(items) / 2
			a, err := c.post(ctx, src, items[:mid], refreshed)
			if err != nil {
				return Result{}, err
			}
			b, err := c.post(ctx, src, items[mid:], refreshed)
			if err != nil {
				if be, ok := err.(*Error); ok {
					for i := range be.Events {
						be.Events[i].Index += mid
					}
				}
				return Result{}, err
			}
			a.Accepted += b.Accepted
			a.Duplicates += b.Duplicates
			a.Gaps = append(a.Gaps, b.Gaps...)
			a.GapsTruncated = a.GapsTruncated || b.GapsTruncated
			return a, nil
		// An ended context keeps the first failure: a refresh could only lose its cause.
		case e.Class == Unauthorized && !*refreshed && ctx.Err() == nil:
			r, ok := c.Tokens.(Refresher)
			if !ok {
				return Result{}, e
			}
			*refreshed = true
			// The refresh fetches a token, so the gate is asked first.
			if c.Gate != nil {
				if _, err := c.ask(ctx); err != nil {
					return Result{}, err
				}
			}
			if err := r.Refresh(ctx); err != nil {
				return Result{}, &Error{Class: Unauthorized, Status: e.Status, Code: e.Code, Detail: "token refresh failed", Cause: err}
			}
			continue
		}
		return Result{}, e
	}
}

func (c *Client) once(ctx context.Context, src Source, items []Item) (Result, error) {
	if c.Gate != nil {
		key, err := c.ask(ctx)
		if err != nil {
			return Result{}, err
		}
		src.Repo = key
	}
	tok, err := c.Tokens.Token(ctx)
	if err != nil {
		return Result{}, &Error{Class: Unauthorized, Detail: "no token available", Cause: err}
	}
	url := strings.TrimRight(c.BaseURL, "/") + "/v1/events"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(encodeBody(src, items)))
	if err != nil {
		return Result{}, &Error{Class: Rejected, Detail: "bad request: invalid base URL"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	if c.Gate != nil {
		// A redirect would be a request the gate was not asked about.
		direct := *hc
		direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &direct
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Result{}, &Error{Class: Retryable, Detail: "transport error: " + redact(err.Error(), tok)}
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if resp.StatusCode == http.StatusOK {
		if rerr != nil {
			return Result{}, &Error{Class: Retryable, Status: 200, Detail: "reading acknowledgement failed"}
		}
		return receipt(body, len(items))
	}
	e := &Error{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	var p struct {
		Code   string `json:"code"`
		Detail string `json:"detail"`
		Errors []struct {
			Index  int    `json:"index"`
			ID     string `json:"id"`
			Field  string `json:"field"`
			Reason string `json:"reason"`
		} `json:"errors"`
	}
	if rerr == nil && json.Unmarshal(body, &p) == nil {
		e.Code, e.Detail = redact(p.Code, tok), redact(p.Detail, tok)
		if e.Code == "INVALID_EVENTS" {
			for _, x := range p.Errors {
				e.Events = append(e.Events, EventError{Index: x.Index, ID: x.ID, Field: x.Field, Reason: x.Reason})
			}
		}
	}
	switch s := resp.StatusCode; {
	case s == http.StatusUnauthorized:
		e.Class = Unauthorized
	case s == http.StatusForbidden:
		e.Class = Forbidden
	case s == http.StatusTooManyRequests || s >= 500:
		e.Class = Retryable
	default:
		e.Class = Rejected
	}
	return Result{}, e
}

// retryAfter parses a delta-seconds value; an HTTP-date or junk gives zero.
func retryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	n, err := strconv.Atoi(v)
	if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(v, "-") {
		return maxRetryAfter
	}
	if err != nil || n < 0 {
		return 0
	}
	if n > int(maxRetryAfter/time.Second) {
		return maxRetryAfter
	}
	return time.Duration(n) * time.Second
}

// Validate each split independently before the loop promotes its scratch cursor.
func receipt(body []byte, sent int) (Result, error) {
	var ack struct {
		Accepted, Duplicates *int
		Gaps                 []Gap
		GapsTruncated        bool
	}
	if len(body) > maxResponse {
		return Result{}, &Error{Class: Rejected, Status: 200, Detail: "acknowledgement exceeds 1 MiB; check server gap reporting"}
	}
	if json.Unmarshal(body, &ack) != nil || ack.Accepted == nil || ack.Duplicates == nil || ack.Gaps == nil ||
		*ack.Accepted < 0 || *ack.Accepted > sent || *ack.Duplicates != sent-*ack.Accepted {
		return Result{}, &Error{Class: Rejected, Status: 200, Detail: fmt.Sprintf("invalid acknowledgement for %d events; check the server URL and response", sent)}
	}
	return Result{Accepted: *ack.Accepted, Duplicates: *ack.Duplicates, Gaps: ack.Gaps, GapsTruncated: ack.GapsTruncated}, nil
}
