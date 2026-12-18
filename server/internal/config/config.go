package config

import (
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/mr-anvesh/forge/server/internal/protocol"
)

type Config struct {
	Addr, DatabaseURL, Token, DeviceID, Cert, Key string
	GitHub                                        *GitHub
	OperatorToken, MetricsToken                   string
}

func Load(env func(string) string, migrateOnly bool) (Config, error) {
	c := Config{
		Addr:          env("FORGE_ADDR"),
		DatabaseURL:   env("FORGE_DATABASE_URL"),
		Token:         env("FORGE_AGENT_TOKEN"),
		DeviceID:      env("FORGE_DEVICE_ID"),
		Cert:          env("FORGE_TLS_CERT"),
		Key:           env("FORGE_TLS_KEY"),
		OperatorToken: env("FORGE_OPERATOR_TOKEN"),
		MetricsToken:  env("FORGE_METRICS_TOKEN"),
	}
	if c.DatabaseURL == "" {
		return Config{}, errors.New("set FORGE_DATABASE_URL")
	}
	if migrateOnly {
		return c, nil
	}
	if c.Addr == "" {
		c.Addr = "127.0.0.1:8080"
	}
	if c.DeviceID == "" {
		c.DeviceID = "simulator"
	}
	if !protocol.ValidID(c.DeviceID) {
		return Config{}, errors.New("invalid FORGE_DEVICE_ID")
	}
	if c.OperatorToken != "" && (len(c.OperatorToken) < 24 || c.OperatorToken == c.Token || strings.ContainsAny(c.OperatorToken, " \t\r\n")) {
		return Config{}, errors.New("FORGE_OPERATOR_TOKEN must be distinct from the simulator token and at least 24 characters without whitespace")
	}
	if t := c.MetricsToken; t != "" && (len(t) < 24 || strings.ContainsAny(t, " \t\r\n") || t == c.OperatorToken || t == c.Token) {
		return Config{}, errors.New("FORGE_METRICS_TOKEN requires a separate secret of at least 24 characters without whitespace")
	}
	if len(c.Token) < 16 || strings.ContainsAny(c.Token, " \t\r\n") {
		return Config{}, errors.New("set FORGE_AGENT_TOKEN to at least 16 characters without whitespace")
	}
	host, _, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return Config{}, errors.New("FORGE_ADDR must be host:port")
	}
	if (c.Cert == "") != (c.Key == "") {
		return Config{}, errors.New("set both FORGE_TLS_CERT and FORGE_TLS_KEY")
	}
	if c.Cert == "" && !net.ParseIP(host).IsLoopback() {
		return Config{}, errors.New("TLS required outside numeric loopback")
	}
	c.GitHub, err = githubConfig(env)
	if err != nil {
		return Config{}, err
	}
	set, device := env("FORGE_PILOT_SET_ID"), env("FORGE_PILOT_DEVICE_ID")
	if set != "" || device != "" {
		id, err := strconv.ParseInt(set, 10, 64)
		if err != nil || id < 1 || !protocol.ValidID(device) || device == c.DeviceID || c.OperatorToken == "" || c.GitHub == nil {
			return Config{}, errors.New("pilot requires a positive FORGE_PILOT_SET_ID, enrolled FORGE_PILOT_DEVICE_ID, GitHub and FORGE_OPERATOR_TOKEN")
		}
		c.GitHub.PilotSet, c.GitHub.PilotDevice = id, device
	}
	if raw := env("FORGE_NETWORK_SET_IDS"); raw != "" {
		if c.GitHub == nil || c.OperatorToken == "" || c.GitHub.PilotSet != 0 {
			return Config{}, errors.New("network execution requires GitHub and FORGE_OPERATOR_TOKEN, with pilot settings unset")
		}
		for _, part := range strings.Split(raw, ",") {
			id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
			if err != nil || id <= 0 || slices.Contains(c.GitHub.NetworkSets, id) {
				return Config{}, errors.New("FORGE_NETWORK_SET_IDS requires distinct positive set IDs")
			}
			c.GitHub.NetworkSets = append(c.GitHub.NetworkSets, id)
		}
	}
	return c, nil
}
