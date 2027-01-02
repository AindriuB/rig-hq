// Package httpx is the HTTP vocabulary shared by every /v1 endpoint:
// RFC 9457 problem bodies, JSON writers, query parsing, cursors and the
// store-error mapping.
package httpx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// RetryAfterSeconds is the delay-seconds value sent with every 503.
const RetryAfterSeconds = "5"

var problemMembers = map[string]bool{"type": true, "title": true, "status": true, "detail": true, "code": true}

// Problem writes an RFC 9457 problem body. ext members named like a standard
// member are ignored.
func Problem(w http.ResponseWriter, status int, code, detail string, ext map[string]any) {
	body := map[string]any{
		"type":   "about:blank",
		"title":  http.StatusText(status),
		"status": status,
		"detail": detail,
		"code":   code,
	}
	for k, v := range ext {
		if !problemMembers[k] {
			body[k] = v
		}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		status = http.StatusInternalServerError
		encoded = []byte(`{"type":"about:blank","title":"Internal Server Error","status":500,"detail":"internal error","code":"INTERNAL"}`)
	}
	if status == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
		w.Header().Set("Retry-After", RetryAfterSeconds)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	writeBody(w, status, append(encoded, '\n'))
}

// JSON writes v as application/json with Cache-Control private, no-cache.
func JSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		Problem(w, http.StatusInternalServerError, "INTERNAL", "internal error", nil)
		return
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	writeJSON(w, status, b)
}

func writeJSON(w http.ResponseWriter, status int, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	writeBody(w, status, append(b, '\n'))
}

func writeBody(w http.ResponseWriter, status int, b []byte) {
	w.WriteHeader(status)
	if _, err := w.Write(b); err != nil {
		slog.Warn("write JSON response", "err", err)
	}
}

// JSONWithETag writes v with a strong ETag and answers a matching
// If-None-Match with 304.
func JSONWithETag(w http.ResponseWriter, r *http.Request, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		Problem(w, http.StatusInternalServerError, "INTERNAL", "internal error", nil)
		return
	}
	sum := sha256.Sum256(b)
	tag := `"` + hex.EncodeToString(sum[:])[:32] + `"`
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if matchesETag(r.Header.Values("If-None-Match"), tag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// RawJSONWithETag is JSONWithETag for a body already encoded: the tag is over
// body, which is written unchanged.
func RawJSONWithETag(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	sum := sha256.Sum256(body)
	tag := `"` + hex.EncodeToString(sum[:])[:32] + `"`
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if matchesETag(r.Header.Values("If-None-Match"), tag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	writeBody(w, status, body)
}

func matchesETag(values []string, tag string) bool {
	for _, v := range values {
		for _, t := range strings.Split(v, ",") {
			t = strings.TrimSpace(t)
			if t == "*" || strings.TrimPrefix(t, "W/") == tag {
				return true
			}
		}
	}
	return false
}

// Query rejects any query parameter not in allowed with 400 UNKNOWN_PARAMETER.
func Query(w http.ResponseWriter, r *http.Request, allowed ...string) (url.Values, bool) {
	q := r.URL.Query()
	var unknown []string
	for k := range q {
		found := false
		for _, a := range allowed {
			if a == k {
				found = true
				break
			}
		}
		if !found {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		Problem(w, http.StatusBadRequest, "UNKNOWN_PARAMETER", "unknown query parameter "+strconv.Quote(unknown[0]), map[string]any{"param": unknown[0]})
		return nil, false
	}
	return q, true
}

// InvalidParam writes 400 INVALID_PARAMETER for param.
func InvalidParam(w http.ResponseWriter, param, detail string) {
	Problem(w, http.StatusBadRequest, "INVALID_PARAMETER", detail, map[string]any{"param": param})
}

// Limit parses the limit parameter: absent gives def; otherwise an integer in 1..max.
func Limit(w http.ResponseWriter, q url.Values, def, max int) (int, bool) {
	s := q.Get("limit")
	if !q.Has("limit") {
		return def, true
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > max {
		InvalidParam(w, "limit", fmt.Sprintf("limit must be an integer from 1 to %d", max))
		return 0, false
	}
	return n, true
}

// EncodeCursor returns base64url (no padding) of the JSON of v.
func EncodeCursor(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reverses EncodeCursor, rejecting unknown fields and trailing data.
func DecodeCursor(s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after cursor")
	}
	return nil
}

// SetNextLink sets a rel="next" Link to the request's path and query with
// param set to value.
func SetNextLink(w http.ResponseWriter, r *http.Request, param, value string) {
	q := r.URL.Query()
	q.Set(param, value)
	w.Header().Set("Link", "<"+r.URL.EscapedPath()+"?"+q.Encode()+`>; rel="next"`)
}

// IsTransient reports whether err is a store failure worth retrying.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		c := pe.Code
		return strings.HasPrefix(c, "08") || strings.HasPrefix(c, "53") || strings.HasPrefix(c, "57P") || c == "40001" || c == "40P01"
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return true
	}
	var ne net.Error
	return pgconn.Timeout(err) || errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded)
}

// StoreError answers a store failure: 503 when transient, else 500. Error
// text is logged, never sent.
func StoreError(w http.ResponseWriter, log *slog.Logger, err error) {
	if IsTransient(err) {
		Problem(w, http.StatusServiceUnavailable, "STORE_UNAVAILABLE", "store unavailable", nil)
		return
	}
	log.Error("store error", "err", err)
	Problem(w, http.StatusInternalServerError, "INTERNAL", "internal error", nil)
}

// NotFound answers 404 NOT_FOUND.
var NotFound http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	Problem(w, http.StatusNotFound, "NOT_FOUND", "not found", nil)
})

// Errors returned by DecodeBody; callers map them to their own detail text.
var (
	ErrBodyUnreadable = errors.New("body unreadable or too large")
	ErrBodyShape      = errors.New("body is not a valid JSON object of the expected shape")
	ErrBodyTrailing   = errors.New("trailing data after body")
)

// unknownKeyError is the ErrBodyShape error for a body with a key v lacks.
type unknownKeyError struct{ key string }

func (e *unknownKeyError) Error() string { return ErrBodyShape.Error() }
func (e *unknownKeyError) Unwrap() error { return ErrBodyShape }

// UnknownKey returns the first unknown JSON key named by an error from
// DecodeBody, unquoted. It reports false for any other error.
func UnknownKey(err error) (string, bool) {
	var u *unknownKeyError
	if errors.As(err, &u) {
		return u.key, true
	}
	return "", false
}

const unknownFieldPrefix = "json: unknown field "

// DecodeBody reads at most max bytes of JSON into v, rejecting unknown fields
// and trailing data. An empty body is accepted when allowEmpty; any other
// body must be a JSON object, so null, arrays and scalars are rejected. It
// writes nothing to w and returns nil, one of the Err* sentinels, or an error
// that matches ErrBodyShape and carries the unknown key (see UnknownKey).
func DecodeBody(w http.ResponseWriter, r *http.Request, max int64, allowEmpty bool, v any) error {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		return ErrBodyUnreadable
	}
	trimmed := bytes.TrimSpace(b)
	if allowEmpty && len(trimmed) == 0 {
		return nil
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ErrBodyShape
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		// encoding/json has no typed error for this; the key is Go-quoted.
		if q, ok := strings.CutPrefix(err.Error(), unknownFieldPrefix); ok {
			if key, uerr := strconv.Unquote(q); uerr == nil {
				return &unknownKeyError{key: key}
			}
		}
		return ErrBodyShape
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ErrBodyTrailing
	}
	return nil
}
