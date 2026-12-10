package onboard

import (
	"context"
	"errors"
	"testing"
)

func TestRevokeProofClient(t *testing.T) { // AC1
	var s seen
	ts := server(t, 204, ``, &s)
	err := client(ts.URL).RevokeServiceToken(context.Background(), "i1")
	ts.Close()
	if err != nil || s.method != "DELETE" || s.path != "/v1/relay-tokens/i1" {
		t.Errorf("204: %v %+v", err, s)
	}
	ts = server(t, 404, `{"code":"NOT_FOUND","detail":"gone"}`, &s)
	err = client(ts.URL).RevokeServiceToken(context.Background(), "i1")
	ts.Close()
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 404 {
		t.Errorf("404: want an *APIError with status 404, got %v", err)
	}
}
