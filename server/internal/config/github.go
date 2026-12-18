package config

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// GitHub is optional. No app configuration means no routes or remote calls.
type GitHub struct {
	ClientID, ClientSecret, KeyFile, BaseURL, WebhookSecret string
	OperatorID                                              int64
	PilotSet                                                int64
	PilotDevice                                             string
	NetworkSets                                             []int64
}

func githubConfig(env func(string) string) (*GitHub, error) {
	c := GitHub{
		ClientID:      env("FORGE_GITHUB_CLIENT_ID"),
		ClientSecret:  env("FORGE_GITHUB_CLIENT_SECRET"),
		KeyFile:       env("FORGE_GITHUB_KEY_FILE"),
		BaseURL:       strings.TrimSuffix(env("FORGE_BASE_URL"), "/"),
		WebhookSecret: env("FORGE_GITHUB_WEBHOOK_SECRET"),
	}
	id := env("FORGE_GITHUB_OPERATOR_ID")
	if c.ClientID == "" && c.ClientSecret == "" && c.KeyFile == "" && c.BaseURL == "" && c.WebhookSecret == "" && id == "" {
		return nil, nil
	}
	operator, err := strconv.ParseInt(id, 10, 64)
	if err != nil || operator <= 0 || c.ClientID == "" || c.ClientSecret == "" || c.KeyFile == "" {
		return nil, errors.New("set FORGE_GITHUB_CLIENT_ID, FORGE_GITHUB_CLIENT_SECRET, FORGE_GITHUB_KEY_FILE and numeric FORGE_GITHUB_OPERATOR_ID together")
	}
	c.OperatorID = operator
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return nil, errors.New("FORGE_BASE_URL must be an HTTPS origin or numeric loopback HTTP origin")
	}
	if c.WebhookSecret != "" && len(c.WebhookSecret) < 16 {
		return nil, errors.New("FORGE_GITHUB_WEBHOOK_SECRET must be at least 16 bytes")
	}
	return &c, nil
}
