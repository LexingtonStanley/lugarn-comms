package appops

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/service"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

var keysOps = []string{"keys-hello", "keys-reply", "keys-submit", "keys-events", "keys-audit"}

func keysPull(op string) bool { return op == "keys-events" || op == "keys-audit" }

// A wire the contract refuses is invalid_request before anything runs.
func TestKeysRequestValidation(t *testing.T) {
	for _, op := range keysOps {
		called := false
		fake := &service.Fake{
			KeysExchangeFunc: func(context.Context, wire.KeysRequest) (wire.KeysWireResult, error) {
				called = true
				return wire.KeysWireResult{Wire: "QQ"}, nil
			},
			KeysPullFunc: func(context.Context, wire.KeysRequest) (wire.KeysItemsResult, error) {
				called = true
				return wire.KeysItemsResult{}, nil
			},
		}
		request := func(fields string) string {
			return `{"protocol":1,"op":"` + op + `","request_id":"r"` + fields + `}`
		}
		for name, body := range map[string]string{
			"349527 characters": request(`,"wire":"` + strings.Repeat("A", 349527) + `"`),
			"padding":           request(`,"wire":"QQ=="`),
			"standard base64":   request(`,"wire":"a+b/"`),
			"empty":             request(`,"wire":""`),
			"null":              request(`,"wire":null`),
			"number":            request(`,"wire":7`),
			"missing":           request(``),
			"shell":             request(`,"wire":"$(touch x);id"`),
			"escaped newline":   request(`,"wire":"QQ\n"`),
			"extra field":       request(`,"wire":"QQ","team":"t"`),
		} {
			t.Run(op+"/"+name, func(t *testing.T) {
				called = false
				var out bytes.Buffer
				if got := Run(context.Background(), op, strings.NewReader(body), &out, fake); got != 2 {
					t.Fatalf("exit %d: %s", got, &out)
				}
				var response wire.Response
				if err := model.DecodeStrict(out.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if response.OK || response.Error.Code != model.ErrorInvalidRequest || *response.RequestID != "r" {
					t.Fatal(out.String())
				}
				if called {
					t.Fatal("the service ran for an invalid request")
				}
			})
		}
		t.Run(op+"/349526 characters", func(t *testing.T) {
			called = false
			var out bytes.Buffer
			body := request(`,"wire":"` + strings.Repeat("A", 349526) + `"`)
			if got := Run(context.Background(), op, strings.NewReader(body), &out, fake); got != 0 || !called {
				t.Fatalf("exit %d, called %v: %s", got, called, &out)
			}
		})
	}
}

func TestKeysResponses(t *testing.T) {
	for _, op := range keysOps {
		t.Run(op, func(t *testing.T) {
			var got wire.KeysRequest
			fake := &service.Fake{
				KeysExchangeFunc: func(_ context.Context, r wire.KeysRequest) (wire.KeysWireResult, error) {
					got = r
					return wire.KeysWireResult{Wire: "QU5TV0VS"}, nil
				},
				KeysPullFunc: func(_ context.Context, r wire.KeysRequest) (wire.KeysItemsResult, error) {
					got = r
					return wire.KeysItemsResult{}, nil
				},
			}
			var out bytes.Buffer
			body := `{"protocol":1,"op":"` + op + `","wire":"UkVR-_"}`
			if code := Run(context.Background(), op, strings.NewReader(body), &out, fake); code != 0 {
				t.Fatalf("exit %d: %s", code, &out)
			}
			if string(got.Op) != op || got.Wire != "UkVR-_" {
				t.Fatalf("%+v", got)
			}
			var raw map[string]any
			if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
				t.Fatal(err)
			}
			result, _ := json.Marshal(raw["result"])
			want := `{"wire":"QU5TV0VS"}`
			if keysPull(op) {
				want = `{"items":[]}`
			}
			if raw["ok"] != true || string(result) != want {
				t.Fatalf("got %s", &out)
			}
			var response wire.Response
			if err := model.DecodeStrict(out.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// keys_refused exits 50 and keys_unavailable 51, with the details as given.
func TestKeysErrorExitCodes(t *testing.T) {
	for _, tc := range []struct {
		err  *model.Error
		exit int
	}{
		{model.NewError(model.ErrorKeysRefused, "Lugarn Keys refused the request").WithDetail("keys_code", "stale_counter"), 50},
		{model.NewError(model.ErrorKeysUnavailable, "Lugarn Keys isn't available on this computer").WithDetail("reason", "daemon_down"), 51},
		{model.NewError(model.ErrorKeysUnavailable, "Lugarn Keys isn't available on this computer").WithDetail("reason", "not_installed"), 51},
		{model.NewError(model.ErrorInternal, "lugarn-keys gave an answer comms can't pass on").WithDetail("cause", "keys_output"), 1},
		{model.NewError(model.ErrorTimeout, "lugarn-keys didn't answer in time").WithDetail("seconds", 100), 43},
	} {
		for _, op := range keysOps {
			t.Run(string(tc.err.Code)+"/"+op, func(t *testing.T) {
				fake := &service.Fake{
					KeysExchangeFunc: func(context.Context, wire.KeysRequest) (wire.KeysWireResult, error) {
						return wire.KeysWireResult{}, tc.err
					},
					KeysPullFunc: func(context.Context, wire.KeysRequest) (wire.KeysItemsResult, error) {
						return wire.KeysItemsResult{}, tc.err
					},
				}
				var out bytes.Buffer
				body := `{"protocol":1,"op":"` + op + `","wire":"QQ"}`
				if got := Run(context.Background(), op, strings.NewReader(body), &out, fake); got != tc.exit {
					t.Fatalf("exit %d want %d: %s", got, tc.exit, &out)
				}
				var response wire.Response
				if err := model.DecodeStrict(out.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if response.OK || response.Error.Code != tc.err.Code || response.Error.Message != tc.err.Message {
					t.Fatal(out.String())
				}
				for k, v := range tc.err.Details {
					if b1, _ := json.Marshal(v); string(b1) != string(mustJSON(t, response.Error.Details[k])) {
						t.Fatalf("details.%s: %s", k, &out)
					}
				}
			})
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
