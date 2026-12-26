package login

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/auth"
)

func TestAPIDo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"method": r.Method, "query": r.URL.RawQuery, "auth": r.Header.Get("Authorization"),
				"type": r.Header.Get("Content-Type"), "accept": r.Header.Get("Accept"), "body": string(body),
			})
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("x", maxBody+1)))
		}
	}))
	defer srv.Close()
	ctx := context.Background()

	api := API{Client: srv.Client(), Base: srv.URL, Token: "tok-123"}
	res, err := api.Do(ctx, http.MethodPost, "/echo?mac=52%3A54", map[string]string{"a": "b"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := res.Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"method": "POST", "query": "mac=52%3A54", "auth": "Bearer tok-123",
		"type": "application/json", "accept": "application/json", "body": `{"a":"b"}`,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}

	anon := API{Client: srv.Client(), Base: srv.URL}
	res, err = anon.Do(ctx, http.MethodGet, "/echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := res.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got["auth"] != "" || got["type"] != "" || got["body"] != "" {
		t.Errorf("anonymous GET sent %q", got)
	}

	if _, err := api.Do(ctx, http.MethodGet, "/big", nil); err == nil || strings.Contains(err.Error(), "tok-123") {
		t.Errorf("oversized body: err = %v", err)
	}
	dead := API{Client: srv.Client(), Base: "http://127.0.0.1:1", Token: "tok-123"}
	if _, err := dead.Do(ctx, http.MethodGet, "/echo", nil); err == nil || strings.Contains(err.Error(), "tok-123") {
		t.Errorf("unreachable server: err = %v", err)
	}
}

func TestResponse(t *testing.T) {
	r := Response{Status: 403, Body: []byte(`{"error":"requires role operator (you are viewer)"}`)}
	if got := r.ErrorMessage(); got != "requires role operator (you are viewer)" {
		t.Errorf("ErrorMessage = %q", got)
	}
	if got := r.String(); got != "HTTP 403: requires role operator (you are viewer)" {
		t.Errorf("String = %q", got)
	}
	if err := r.Expect(403); err != nil {
		t.Errorf("Expect(403) = %v", err)
	}
	if err := r.Expect(200); err == nil || err.Error() != "got HTTP 403: requires role operator (you are viewer), want HTTP 200" {
		t.Errorf("Expect(200) = %v", err)
	}
	ok := Response{Status: 200, Body: []byte(`{"joinToken":"secret-join"}`)}
	if got := ok.String(); got != "HTTP 200 (27-byte body)" {
		t.Errorf("String = %q", got)
	}
	if ok.ErrorMessage() != "" {
		t.Errorf("ErrorMessage of a success = %q", ok.ErrorMessage())
	}
	long := Response{Status: 400, Body: []byte(`{"error":"` + strings.Repeat("e", 400) + `"}`)}
	if n := len(long.String()); n > len("HTTP 400: ")+300 {
		t.Errorf("String is %d bytes long", n)
	}

	var me auth.Me
	if err := (Response{Status: 200, Body: []byte(`{"mode":"oidc","authenticated":false}`)}).Decode(&me); err != nil || me.Mode != auth.ModeOIDC {
		t.Errorf("Decode = %+v, %v", me, err)
	}
	for _, bad := range []string{`{"mode":"oidc","surprise":"secret-join"}`, `{"mode":"oidc"} {}`, `secret-join`} {
		err := (Response{Status: 200, Body: []byte(bad)}).Decode(&me)
		if err == nil {
			t.Errorf("Decode accepted %q", bad)
			continue
		}
		if strings.Contains(err.Error(), "secret-join") {
			t.Errorf("Decode error %q echoes the body", err)
		}
	}
}

func TestEnrollRequestJSON(t *testing.T) {
	data, err := json.Marshal(EnrollRequest{Token: "t", MAC: "52:54:00:77:00:92", Hostname: "h", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"token":"t","mac":"52:54:00:77:00:92","hostname":"h","arch":"amd64"}`; string(data) != want {
		t.Errorf("EnrollRequest = %s, want %s", data, want)
	}
	var res EnrollResponse
	body := `{"mac":"m","hostname":"h","joinToken":"j","endpoint":"e","k0sVersion":"v","k0sURL":"u","k0sSHA256":"s","bootyURL":"b"}`
	if err := (Response{Status: 200, Body: []byte(body)}).Decode(&res); err != nil {
		t.Fatal(err)
	}
	if res != (EnrollResponse{MAC: "m", Hostname: "h", JoinToken: "j", Endpoint: "e", K0sVersion: "v", K0sURL: "u", K0sSHA256: "s", BootyURL: "b"}) {
		t.Errorf("EnrollResponse = %+v", res)
	}
}
