package github

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/mr-anvesh/forge/server/internal/config"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeREST(handler func(*http.Request) (int, string)) *rest {
	return &rest{
		client: &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			status, b := handler(r)
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(b)), Header: make(http.Header), Request: r}, nil
		})},
		jwt:    scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "app-only", nil }),
		tokens: map[repoKey]accessToken{},
	}
}
func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const goodInstallation = `{"id":11,"permissions":{"actions":"read","metadata":"read","administration":"write"}}`
const repoJSON = `{"id":22,"full_name":"test/demo","permissions":{"admin":true}}`

var demo = Repository{ID: 22, Name: "test/demo", Installation: 11}

func githubAPI(t *testing.T, extra func(*http.Request) (int, string)) *rest {
	return fakeREST(func(r *http.Request) (int, string) {
		path := r.URL.Path
		var want, body string
		switch path {
		case "/user/installations":
			want = "user"
			body = `{"installations":[` + goodInstallation + `]}`
		case "/user/installations/11/repositories":
			want = "user"
			body = `{"repositories":[` + repoJSON + `]}`
		case "/repos/test/demo/installation":
			want = "app-only"
			body = goodInstallation
		case "/app/installations/11/access_tokens":
			want = "app-only"
			var req struct {
				IDs []int64 `json:"repository_ids"`
			}
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&req) != nil || len(req.IDs) != 1 || req.IDs[0] != 22 {
				t.Error("token scope")
			}
			body = fmt.Sprintf(`{"token":"installation","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case "/repos/test/demo":
			if r.Header.Get("Authorization") == "Bearer user" {
				return 200, repoJSON
			}
			want = "installation"
			body = repoJSON
		case "/repos/test/demo/actions/runners":
			want = "installation"
			body = `{"runners":[]}`
		default:
			if r.Header.Get("Authorization") != "Bearer installation" {
				t.Error("expected installation access")
			}
			if extra != nil {
				return extra(r)
			}
			t.Errorf("unexpected endpoint %s", path)
			return 500, ""
		}
		if r.Header.Get("Authorization") != "Bearer "+want {
			t.Errorf("incorrect credential for %s", path)
		}
		return 200, body
	})
}

func TestBrowserSignIn(t *testing.T) {
	a := &App{cfg: config.GitHub{ClientID: "app", ClientSecret: "secret", OperatorID: 45, BaseURL: "https://forge.test"}}
	var challenge string
	var operatorID = 45
	a.api = fakeREST(func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			var form map[string]string
			if json.NewDecoder(r.Body).Decode(&form) != nil {
				t.Fatal("oauth request")
			}
			hash := sha256.Sum256([]byte(form["code_verifier"]))
			if base64.RawURLEncoding.EncodeToString(hash[:]) != challenge || form["code"] != "test" || form["client_secret"] != "secret" {
				t.Fatal("incorrect PKCE exchange")
			}
			return 200, `{"access_token":"sensitive-user-token"}`
		case "/user":
			if r.Header.Get("Authorization") != "Bearer sensitive-user-token" {
				t.Fatal("wrong bearer")
			}
			return 200, fmt.Sprintf(`{"id":%d}`, operatorID)
		}
		t.Fatal("unexpected endpoint")
		return 500, ""
	})
	mux := http.NewServeMux()
	a.Register(mux)
	for _, tc := range []struct {
		stateOK    bool
		user, want int
	}{{false, 45, 403}, {true, 46, 403}, {true, 45, 303}} {
		operatorID = tc.user
		login := httptest.NewRecorder()
		mux.ServeHTTP(login, httptest.NewRequest("GET", "/github/login", nil))
		u, err := url.Parse(login.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		if u.Host != "github.com" || u.Query().Get("code_challenge_method") != "S256" {
			t.Fatal("missing PKCE")
		}
		challenge = u.Query().Get("code_challenge")
		state := u.Query().Get("state")
		if !tc.stateOK {
			state += "incorrect"
		}
		cb := httptest.NewRequest("GET", "/github/callback?code=test&state="+state, nil)
		cb.AddCookie(login.Result().Cookies()[0])
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, cb)
		if out.Code != tc.want || strings.Contains(out.Header().Get("Set-Cookie"), "sensitive-user-token") {
			t.Fatal(out.Code)
		}
		replay := httptest.NewRecorder()
		mux.ServeHTTP(replay, cb)
		if replay.Code != 403 {
			t.Error("callback replay accepted")
		}
	}
}

func TestPagingAndBackoff(t *testing.T) {
	calls := 0
	api := fakeREST(func(r *http.Request) (int, string) {
		calls++
		if r.URL.Query().Get("page") != fmt.Sprint(calls) || r.URL.Query().Get("status") != "queued" {
			t.Fatal(r.URL)
		}
		if calls == 1 {
			return 200, `{"total_count":101,"items":[` + strings.Repeat("1,", 99) + `1]}`
		}
		return 200, `{"total_count":101,"items":[2]}`
	})
	result, err := pages[int](t.Context(), api, "token", "/items?status=queued", "items", 2)
	if err != nil || len(result) != 101 || result[100] != 2 {
		t.Fatal(err, result)
	}
	api.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 429, Body: http.NoBody, Header: http.Header{"Retry-After": {"120"}}}, nil
	})
	for range 2 {
		if !errors.Is(api.get(t.Context(), "token", "/items", nil), apiError(429)) {
			t.Fatal("expected rate limit")
		}
	}
	if calls != 3 || time.Until(api.resume) < time.Minute {
		t.Fatal("did not honor retry-after")
	}
}

func TestChoiceFiltering(t *testing.T) {
	a := githubAPI(t, nil)
	repos, err := a.choices(t.Context(), "user")
	if err != nil || len(repos) != 1 || repos[0].ID != 22 || repos[0].Installation != 11 {
		t.Fatal(repos, err)
	}
	for _, raw := range []string{`{"id":1}`, strings.Replace(goodInstallation, "write", "read", 1), strings.Replace(goodInstallation, `"id":11`, `"id":11,"suspended_at":"2026-01-01T00:00:00Z"`, 1)} {
		var inst installation
		if json.Unmarshal([]byte(raw), &inst) != nil || inst.allowed() {
			t.Error("accepted invalid installation")
		}
	}
	if architecture([]string{"ubuntu-latest"}) != "" || architecture([]string{"forge-linux-x64", "forge-linux-arm64"}) != "" {
		t.Error("ambiguous architecture")
	}
}

func TestAccessRevokedOrChanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"removed", 404, "{}"},
		{"wrong installation", 200, strings.Replace(goodInstallation, "11", "12", 1)},
		{"missing actions", 200, strings.Replace(goodInstallation, "actions", "issues", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := fakeREST(func(r *http.Request) (int, string) {
				if r.URL.Path != "/repos/test/demo/installation" {
					t.Fatalf("continued after access failure: %s", r.URL.Path)
				}
				return tc.code, tc.body
			})
			if _, err := api.validate(t.Context(), demo); !errors.Is(err, errAccess) {
				t.Fatal(err)
			}
		})
	}
}

func TestEnableRequiresAdmin(t *testing.T) {
	a := App{api: fakeREST(func(r *http.Request) (int, string) {
		if r.URL.Path != "/repos/test/demo" {
			t.Fatal("must stop before requesting installation access")
		}
		return 200, strings.Replace(repoJSON, "true", "false", 1)
	})}
	if err := a.enable(t.Context(), "user", demo, "x64"); !errors.Is(err, errAccess) {
		t.Fatal(err)
	}
}
