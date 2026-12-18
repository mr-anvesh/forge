package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/config"
)

const apiRoot = "https://api.github.com"
const oauthRoot = "https://github.com/login/oauth"
const pageSize = 100
const maxPages = 5

// Long polls have their own dedicated sessions. Bound shorter API work
// across all repositories so a burst of completions cannot exhaust sockets.
var apiCalls = make(chan struct{}, 8)

var (
	errAccess   = errors.New("installation, permissions or repository access unavailable")
	errConflict = errors.New("runner label conflict or scale set ownership mismatch")
	errLimit    = errors.New("GitHub listing exceeded the configured page bound")
	fullName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
)

type Repository struct {
	ID           int64  `json:"id"`
	Name         string `json:"full_name"`
	Installation int64  `json:"-"`
	Permissions  struct {
		Admin bool `json:"admin"`
	} `json:"permissions"`
}

func (r Repository) valid() bool {
	return r.ID > 0 && r.Installation > 0 && fullName.MatchString(r.Name) && !strings.HasSuffix(r.Name, "/.") && !strings.HasSuffix(r.Name, "/..")
}

type installation struct {
	ID          int64             `json:"id"`
	Suspended   *time.Time        `json:"suspended_at"`
	Permissions map[string]string `json:"permissions"`
}

func (i installation) allowed() bool {
	p := i.Permissions
	return i.ID > 0 && i.Suspended == nil && p["administration"] == "write" && p["metadata"] == "read" && (p["actions"] == "read" || p["actions"] == "write")
}

type App struct {
	cfg     config.GitHub
	db      *pgxpool.Pool
	api     *rest
	sets    func(Repository) (remote, error)
	grants  Grants // nil until there is a funded execution path
	network *allocator
	auth    browser
	wake    chan struct{}
}

type rest struct {
	client *http.Client
	jwt    scaleset.JWTProvider
	mu     sync.Mutex
	tokens map[repoKey]accessToken
	resume time.Time
}

type repoKey struct{ installation, repo int64 }
type accessToken struct {
	Token  string    `json:"token"`
	Expiry time.Time `json:"expires_at"`
}

func New(cfg config.GitHub, db *pgxpool.Pool) (*App, error) {
	pem, err := os.ReadFile(cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("GitHub App key file: %w", err)
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(pem)
	if err != nil {
		return nil, errors.New("GitHub App key must be an RSA private key in PEM format")
	}
	signer := &scaleset.SignerJWTProvider{ClientID: cfg.ClientID, Signer: key}
	api := &rest{client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, jwt: signer, tokens: make(map[repoKey]accessToken)}
	a := &App{cfg: cfg, db: db, api: api, wake: make(chan struct{}, 1)}
	a.sets = func(r Repository) (remote, error) { return newRemote(r, signer) }
	return a, nil
}

type apiError int

func (e apiError) Error() string { return fmt.Sprintf("GitHub returned HTTP %d", e) }

func (a *rest) throttle(err error) {
	var limit *scaleset.RateLimitError
	if errors.As(err, &limit) {
		until := time.Now().Add(max(time.Minute, limit.RetryAfter))
		a.mu.Lock()
		if until.After(a.resume) {
			a.resume = until
		}
		a.mu.Unlock()
	}
}

// Never include tokens, OAuth codes, response bodies or signed URLs in errors.
func (a *rest) request(ctx context.Context, token, endpoint string, body, out any) error {
	select {
	case apiCalls <- struct{}{}:
		defer func() { <-apiCalls }()
	case <-ctx.Done():
		return ctx.Err()
	}
	a.mu.Lock()
	limited := time.Now().Before(a.resume)
	a.mu.Unlock()
	if limited {
		return apiError(429)
	}
	method := http.MethodGet
	var data io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		data = bytes.NewReader(encoded)
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, data)
	if err != nil {
		return errors.New("invalid GitHub endpoint")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "forge-server")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return errors.New("GitHub request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 || resp.StatusCode == 403 || resp.Header.Get("X-RateLimit-Remaining") == "0" {
		now := time.Now()
		until := now.Add(time.Minute)
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			until = now.Add(time.Duration(s) * time.Second)
		} else if retry, err := http.ParseTime(resp.Header.Get("Retry-After")); err == nil && retry.After(now) {
			until = retry
		} else if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && resp.Header.Get("X-RateLimit-Remaining") == "0" && reset > now.Unix() {
			until = time.Unix(reset, 0)
		}
		a.mu.Lock()
		if until.After(a.resume) {
			a.resume = until
		}
		a.mu.Unlock()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return apiError(resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return errors.New("invalid GitHub response")
	}
	return nil
}

func (a *rest) get(ctx context.Context, token, path string, out any) error {
	return a.request(ctx, token, apiRoot+path, nil, out)
}

func (a *rest) installation(ctx context.Context, r Repository) error {
	if !r.valid() {
		return errAccess
	}
	t, err := a.jwt.Token(ctx)
	if err != nil {
		return err
	}
	var i installation
	err = a.get(ctx, t, "/repos/"+r.Name+"/installation", &i)
	if errors.Is(err, apiError(404)) {
		return errAccess
	}
	if err != nil {
		return err
	}
	if i.ID != r.Installation || !i.allowed() {
		return errAccess
	}
	return nil
}

func (a *rest) token(ctx context.Context, r Repository) (string, error) {
	k := repoKey{r.Installation, r.ID}
	a.mu.Lock()
	cached := a.tokens[k]
	a.mu.Unlock()
	if cached.Expiry.After(time.Now().Add(time.Minute)) {
		return cached.Token, nil
	}
	t, err := a.jwt.Token(ctx)
	if err != nil {
		return "", err
	}
	var access accessToken
	err = a.request(ctx, t, fmt.Sprintf("%s/app/installations/%d/access_tokens", apiRoot, r.Installation),
		map[string]any{"repository_ids": []int64{r.ID}}, &access)
	if err != nil {
		return "", err
	}
	if access.Token == "" || !access.Expiry.After(time.Now()) {
		return "", errAccess
	}
	a.mu.Lock()
	a.tokens[k] = access
	a.mu.Unlock()
	return access.Token, nil
}

// Resolve the numeric identity again to detect transfers, name reuse and revocation.
func (a *rest) validate(ctx context.Context, r Repository) (string, error) {
	if err := a.installation(ctx, r); err != nil {
		return "", err
	}
	t, err := a.token(ctx, r)
	if err != nil {
		return "", err
	}
	var got Repository
	if err := a.get(ctx, t, "/repos/"+r.Name, &got); err != nil {
		if errors.Is(err, apiError(401)) {
			a.mu.Lock()
			delete(a.tokens, repoKey{r.Installation, r.ID})
			a.mu.Unlock()
		}
		if errors.Is(err, apiError(404)) {
			return "", errAccess
		}
		return "", err
	}
	if got.ID != r.ID || !strings.EqualFold(got.Name, r.Name) {
		return "", errAccess
	}
	return t, nil
}

// Bound every list and fail closed if an ownership or label check was incomplete.
func pages[T any](ctx context.Context, a *rest, t, path, key string, max int) ([]T, error) {
	var all []T
	u, err := url.Parse(path)
	if err != nil {
		return nil, err
	}
	for page := 1; page <= max; page++ {
		q := u.Query()
		q.Set("page", strconv.Itoa(page))
		q.Set("per_page", strconv.Itoa(pageSize))
		u.RawQuery = q.Encode()
		var data map[string]json.RawMessage
		if err := a.get(ctx, t, u.String(), &data); err != nil {
			return nil, err
		}
		var items []T
		if err := json.Unmarshal(data[key], &items); err != nil || items == nil {
			return nil, errors.New("missing GitHub collection")
		}
		all = append(all, items...)
		var total int
		if json.Unmarshal(data["total_count"], &total) == nil {
			if total <= len(all) {
				return all, nil
			}
			if len(items) == 0 {
				return all, errLimit
			}
		} else if len(items) < pageSize {
			return all, nil
		}
	}
	return all, errLimit
}

func (a *rest) choices(ctx context.Context, t string) ([]Repository, error) {
	installs, err := pages[installation](ctx, a, t, "/user/installations", "installations", maxPages)
	if err != nil {
		return nil, err
	}
	var result []Repository
	for _, i := range installs {
		if !i.allowed() {
			continue
		}
		repos, err := pages[Repository](ctx, a, t, fmt.Sprintf("/user/installations/%d/repositories", i.ID), "repositories", maxPages)
		if err != nil {
			return nil, err
		}
		for _, r := range repos {
			r.Installation = i.ID
			if r.valid() {
				result = append(result, r)
			}
		}
	}
	return result, nil
}
