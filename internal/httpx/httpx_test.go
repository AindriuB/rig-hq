package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestProblem(t *testing.T) {
	w := httptest.NewRecorder()
	Problem(w, 422, "INVALID_EVENTS", "bad", map[string]any{"index": 3, "status": 1, "code": "X"})
	if w.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatal(w.Header())
	}
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 6 || m["type"] != "about:blank" || m["title"] != "Unprocessable Entity" || m["status"] != float64(422) ||
		m["detail"] != "bad" || m["code"] != "INVALID_EVENTS" || m["index"] != float64(3) {
		t.Fatalf("%v", m)
	}
	if w.Header().Get("Retry-After") != "" {
		t.Fatal("unexpected Retry-After")
	}
	w = httptest.NewRecorder()
	Problem(w, 503, "X", "d", nil)
	if w.Header().Get("Retry-After") != "5" {
		t.Fatal(w.Header())
	}
	w = httptest.NewRecorder()
	w.Header().Set("Retry-After", "30")
	Problem(w, 503, "X", "d", nil)
	if w.Header().Get("Retry-After") != "30" {
		t.Fatal(w.Header())
	}
}

func TestJSONWithETag(t *testing.T) {
	do := func(v any, inm string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/", nil)
		if inm != "" {
			r.Header.Set("If-None-Match", inm)
		}
		w := httptest.NewRecorder()
		JSONWithETag(w, r, v)
		return w
	}
	first := do(map[string]int{"a": 1}, "")
	tag := first.Header().Get("ETag")
	if first.Code != 200 || len(tag) != 34 || tag[0] != '"' || first.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("%d %q", first.Code, tag)
	}
	for _, inm := range []string{tag, "W/" + tag, "*", `"zzz", ` + tag} {
		w := do(map[string]int{"a": 1}, inm)
		if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != tag || w.Header().Get("Cache-Control") != "private, no-cache" {
			t.Errorf("%q: %d %q", inm, w.Code, w.Body)
		}
	}
	if w := do(map[string]int{"a": 1}, `"other"`); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if do(map[string]int{"a": 2}, "").Header().Get("ETag") == tag {
		t.Fatal("etag unchanged")
	}
}

func TestRawJSONWithETag(t *testing.T) {
	body := []byte("{ \"a\" : \"<&>\" }")
	do := func(inm string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/", nil)
		if inm != "" {
			r.Header.Set("If-None-Match", inm)
		}
		w := httptest.NewRecorder()
		RawJSONWithETag(w, r, 200, body)
		return w
	}
	first := do("")
	tag := first.Header().Get("ETag")
	if first.Code != 200 || !bytes.Equal(first.Body.Bytes(), body) || len(tag) != 34 ||
		first.Header().Get("Cache-Control") != "private, no-cache" || first.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %q %q", first.Code, tag, first.Body)
	}
	w := do(tag)
	if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != tag || w.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	if do(`"other"`).Code != 200 {
		t.Fatal("other tag")
	}
}

func TestQuery(t *testing.T) {
	w := httptest.NewRecorder()
	if _, ok := Query(w, httptest.NewRequest("GET", "/?a=1&z=2&b=3", nil), "a"); ok ||
		w.Code != 400 || !strings.Contains(w.Body.String(), `"code":"UNKNOWN_PARAMETER"`) || !strings.Contains(w.Body.String(), `"param":"b"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	q, ok := Query(w, httptest.NewRequest("GET", "/?a=1", nil), "a", "b")
	if !ok || q.Get("a") != "1" {
		t.Fatal("rejected valid query")
	}
}

func TestLimit(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int
		ok   bool
	}{{"", 50, true}, {"limit=0", 0, false}, {"limit=x", 0, false}, {"limit=-1", 0, false}, {"limit=201", 0, false}, {"limit=200", 200, true}, {"limit=1", 1, true}} {
		q, _ := url.ParseQuery(c.in)
		w := httptest.NewRecorder()
		n, ok := Limit(w, q, 50, 200)
		if n != c.want || ok != c.ok {
			t.Errorf("%q: %d %v", c.in, n, ok)
		}
		if !ok && (w.Code != 400 || !strings.Contains(w.Body.String(), `"code":"INVALID_PARAMETER"`) || !strings.Contains(w.Body.String(), `"param":"limit"`)) {
			t.Errorf("%q: %d %s", c.in, w.Code, w.Body)
		}
	}
}

func TestCursor(t *testing.T) {
	type cur struct {
		ID int64  `json:"id"`
		T  string `json:"t"`
	}
	s := EncodeCursor(cur{7, "x"})
	var got cur
	if err := DecodeCursor(s, &got); err != nil || got != (cur{7, "x"}) {
		t.Fatal(got, err)
	}
	if strings.ContainsAny(s, "=+/") {
		t.Fatal(s)
	}
	bad := []string{
		"!" + s[1:],
		EncodeCursor(map[string]any{"id": 1, "extra": 2}),
		s + "e30",        // trailing garbage after valid base64 body
		"eyJpZCI6MX17fQ", // {"id":1}{}
		"bm90IGpzb24",    // not json
		"",
	}
	for _, b := range bad {
		if err := DecodeCursor(b, &cur{}); err == nil {
			t.Errorf("decoded %q", b)
		}
	}
}

func TestNextLink(t *testing.T) {
	w := httptest.NewRecorder()
	SetNextLink(w, httptest.NewRequest("GET", "/v1/tasks?limit=5&cursor=old&state=open", nil), "cursor", "NEW")
	l := w.Header().Get("Link")
	if !strings.HasPrefix(l, "</v1/tasks?") || !strings.HasSuffix(l, `>; rel="next"`) ||
		!strings.Contains(l, "cursor=NEW") || !strings.Contains(l, "limit=5") || !strings.Contains(l, "state=open") || strings.Contains(l, "old") {
		t.Fatal(l)
	}
}

func TestNextLinkKeepsEscapedPath(t *testing.T) {
	w := httptest.NewRecorder()
	SetNextLink(w, httptest.NewRequest("GET", "/v1/tasks/a%3Fb%3E/events?limit=2", nil), "cursor", "N")
	if l := w.Header().Get("Link"); !strings.HasPrefix(l, "</v1/tasks/a%3Fb%3E/events?") {
		t.Fatal(l)
	}
}

func TestStoreError(t *testing.T) {
	log := discard()
	for _, err := range []error{&pgconn.PgError{Code: "08006", Message: "conn"}, context.DeadlineExceeded, &pgconn.PgError{Code: "40P01"}} {
		w := httptest.NewRecorder()
		StoreError(w, log, err)
		if w.Code != 503 || w.Header().Get("Retry-After") != RetryAfterSeconds || !strings.Contains(w.Body.String(), "STORE_UNAVAILABLE") {
			t.Errorf("%v: %d %v", err, w.Code, w.Header())
		}
	}
	w := httptest.NewRecorder()
	StoreError(w, log, &pgconn.PgError{Code: "23505", Message: "duplicate key secret-event-text"})
	if w.Code != 500 || strings.Contains(w.Body.String(), "secret-event-text") || strings.Contains(w.Body.String(), "23505") || !strings.Contains(w.Body.String(), `"code":"INTERNAL"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	StoreError(w, log, errors.New("plain secret-event-text"))
	if w.Code != 500 || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestIsTransient(t *testing.T) {
	for code, want := range map[string]bool{"53300": true, "57P01": true, "40001": true, "23505": false, "42P01": false} {
		if IsTransient(&pgconn.PgError{Code: code}) != want {
			t.Errorf("%s", code)
		}
	}
	if IsTransient(nil) || IsTransient(errors.New("x")) {
		t.Error("non-transient flagged")
	}
}

func TestNotFound(t *testing.T) {
	w := httptest.NewRecorder()
	NotFound.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"code":"NOT_FOUND"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestDecodeBody(t *testing.T) {
	type target struct {
		Team string `json:"team"`
	}
	const max = 64
	cases := []struct {
		name       string
		body       string
		allowEmpty bool
		want       error
		wantTeam   string
	}{
		{"valid", `{"team":"a"}`, false, nil, "a"},
		{"valid trailing whitespace", "{\"team\":\"a\"} \n", false, nil, "a"},
		{"over max", `{"team":"` + strings.Repeat("a", max) + `"}`, false, ErrBodyUnreadable, ""},
		{"empty allowed", "", true, nil, ""},
		{"whitespace allowed", " \n\t", true, nil, ""},
		{"empty not allowed", "", false, ErrBodyShape, ""},
		{"whitespace not allowed", " \n", false, ErrBodyShape, ""},
		{"unknown field", `{"team":"a","x":1}`, false, ErrBodyShape, ""},
		{"malformed", `{"team":`, false, ErrBodyShape, ""},
		{"null", `null`, false, ErrBodyShape, ""},
		{"null padded", " null ", true, ErrBodyShape, ""},
		{"array", `[]`, false, ErrBodyShape, ""},
		{"scalar", `"a"`, false, ErrBodyShape, ""},
		{"trailing object", `{}{}`, false, ErrBodyTrailing, ""},
		{"trailing junk", `{"team":"a"} x`, false, ErrBodyTrailing, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
			var v target
			err := DecodeBody(w, r, max, c.allowEmpty, &v)
			if !errors.Is(err, c.want) || (c.want == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if c.want == nil && v.Team != c.wantTeam {
				t.Fatalf("team = %q, want %q", v.Team, c.wantTeam)
			}
			if w.Body.Len() != 0 {
				t.Fatalf("wrote to w: %q", w.Body.String())
			}
		})
	}
}

func TestDecodeBodyUnknownKey(t *testing.T) {
	type target struct {
		Team string `json:"team"`
	}
	cases := []struct {
		name, body string
		key        string
		ok         bool
	}{
		{"unknown", `{"team":"a","x":1}`, "x", true},
		{"first of several", `{"b":1,"team":"a","a":2}`, "b", true},
		{"quoted key", `{"we\"ird":1}`, `we"ird`, true},
		{"malformed", `{"team":`, "", false},
		{"non-object", `[]`, "", false},
		{"trailing", `{"team":"a"} x`, "", false},
		{"valid", `{"team":"a"}`, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
			err := DecodeBody(httptest.NewRecorder(), r, 64, false, &target{})
			key, ok := UnknownKey(err)
			if ok != c.ok || key != c.key {
				t.Fatalf("UnknownKey = %q, %v; want %q, %v (err %v)", key, ok, c.key, c.ok, err)
			}
			if c.ok && !errors.Is(err, ErrBodyShape) {
				t.Fatalf("err %v does not match ErrBodyShape", err)
			}
		})
	}
}

func TestJSONEncodingFailure(t *testing.T) {
	w := httptest.NewRecorder()
	JSON(w, 200, make(chan int))
	if w.Code != 500 || w.Header().Get("Content-Type") != "application/problem+json" || !json.Valid(w.Body.Bytes()) {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestProblemWithUnencodableExtension(t *testing.T) {
	w := httptest.NewRecorder()
	Problem(w, 503, "UNAVAILABLE", "temporary", map[string]any{"invalid": make(chan int)})
	if w.Code != 500 || w.Header().Get("Retry-After") != "" || !json.Valid(w.Body.Bytes()) {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}
}
