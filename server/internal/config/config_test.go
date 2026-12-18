package config

import "testing"

func TestLoad(t *testing.T) {
	values := map[string]string{"FORGE_DATABASE_URL": "local"}
	env := func(k string) string { return values[k] }
	if _, e := Load(env, true); e != nil {
		t.Fatal(e)
	}
	if _, e := Load(env, false); e == nil {
		t.Fatal("missing token accepted")
	}
	values["FORGE_AGENT_TOKEN"] = "local-simulator-test"
	if c, e := Load(env, false); e != nil || c.Addr != "127.0.0.1:8080" {
		t.Fatal("default listener", e)
	}
	values["FORGE_ADDR"] = "0.0.0.0:8080"
	if _, e := Load(env, false); e == nil {
		t.Fatal("plaintext LAN allowed")
	}
	values["FORGE_TLS_CERT"] = "cert.pem"
	if _, e := Load(env, false); e == nil {
		t.Fatal("missing key allowed")
	}
	values["FORGE_TLS_KEY"] = "key.pem"
	if _, e := Load(env, false); e != nil {
		t.Fatal(e)
	}
}

func TestOptionalOperatorToken(t *testing.T) {
	values := map[string]string{"FORGE_AGENT_TOKEN": "local-simulator-test-token", "FORGE_DATABASE_URL": "local"}
	env := func(k string) string { return values[k] }
	for _, invalid := range []string{"short", "some invalid operator token", values["FORGE_AGENT_TOKEN"]} {
		values["FORGE_OPERATOR_TOKEN"] = invalid
		if _, err := Load(env, false); err == nil {
			t.Fatal("invalid operator token accepted")
		}
	}
	values["FORGE_OPERATOR_TOKEN"] = "local-test-operator-credential"
	if c, err := Load(env, false); err != nil || c.OperatorToken != values["FORGE_OPERATOR_TOKEN"] {
		t.Fatal("operator token unavailable", err)
	}
}

func TestGitHubOptional(t *testing.T) {
	values := map[string]string{"FORGE_AGENT_TOKEN": "valid-local-token", "FORGE_DATABASE_URL": "local"}
	env := func(k string) string { return values[k] }
	if c, err := Load(env, false); err != nil || c.GitHub != nil {
		t.Fatal("default must remain offline", err)
	}
	values["FORGE_GITHUB_CLIENT_ID"] = "app"
	if _, err := Load(env, false); err == nil {
		t.Fatal("partial settings accepted")
	}
	values["FORGE_GITHUB_CLIENT_SECRET"] = "secret"
	values["FORGE_GITHUB_OPERATOR_ID"] = "43"
	values["FORGE_GITHUB_KEY_FILE"] = "private.pem"
	for _, base := range []string{"http://forge.test", "https://host/path", "https://secret@host", "https://host/?code=secret"} {
		values["FORGE_BASE_URL"] = base
		if _, err := Load(env, false); err == nil {
			t.Fatal("accepted", base)
		}
	}
	values["FORGE_BASE_URL"] = "http://127.0.0.1:8080/"
	if c, err := Load(env, false); err != nil || c.GitHub.OperatorID != 43 || c.GitHub.BaseURL != "http://127.0.0.1:8080" {
		t.Fatal(err)
	}
}

func TestPilotRequiresExplicitScope(t *testing.T) {
	values := map[string]string{"FORGE_DATABASE_URL": "local", "FORGE_AGENT_TOKEN": "local-simulator-test",
		"FORGE_PILOT_DEVICE_ID": "node-test", "FORGE_PILOT_SET_ID": "42", "FORGE_OPERATOR_TOKEN": "local-test-operator-credential",
		"FORGE_GITHUB_CLIENT_ID": "id", "FORGE_GITHUB_CLIENT_SECRET": "secret", "FORGE_GITHUB_OPERATOR_ID": "45",
		"FORGE_GITHUB_KEY_FILE": "test.pem", "FORGE_BASE_URL": "https://forge.test"}
	env := func(k string) string { return values[k] }
	c, err := Load(env, false)
	if err != nil || c.GitHub.PilotSet != 42 || c.GitHub.PilotDevice != "node-test" {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"FORGE_OPERATOR_TOKEN": "", "FORGE_PILOT_DEVICE_ID": "simulator", "FORGE_PILOT_SET_ID": "0"} {
		old := values[k]
		values[k] = v
		if _, err := Load(env, false); err == nil {
			t.Error("accepted", k)
		}
		values[k] = old
	}
}

func TestNetworkRequiresExplicitScope(t *testing.T) {
	values := map[string]string{"FORGE_DATABASE_URL": "local", "FORGE_AGENT_TOKEN": "local-simulator-test",
		"FORGE_NETWORK_SET_IDS": "2, 4", "FORGE_OPERATOR_TOKEN": "local-test-operator-credential",
		"FORGE_GITHUB_CLIENT_ID": "id", "FORGE_GITHUB_CLIENT_SECRET": "secret", "FORGE_GITHUB_OPERATOR_ID": "45",
		"FORGE_GITHUB_KEY_FILE": "test.pem", "FORGE_BASE_URL": "https://forge.test"}
	env := func(k string) string { return values[k] }
	c, err := Load(env, false)
	if err != nil || len(c.GitHub.NetworkSets) != 2 || c.GitHub.NetworkSets[1] != 4 {
		t.Fatal(err)
	}
	for _, raw := range []string{"0", "2,2", "1,", "-1", "invalid"} {
		values["FORGE_NETWORK_SET_IDS"] = raw
		if _, err := Load(env, false); err == nil {
			t.Fatal("accepted", raw)
		}
	}
	values["FORGE_NETWORK_SET_IDS"] = "1"
	values["FORGE_PILOT_DEVICE_ID"] = "node"
	values["FORGE_PILOT_SET_ID"] = "1"
	if _, err := Load(env, false); err == nil {
		t.Fatal("pilot and network enabled together")
	}
}

func TestMetricsSecret(t *testing.T) {
	values := map[string]string{"FORGE_DATABASE_URL": "local", "FORGE_AGENT_TOKEN": "local-simulator-test-token", "FORGE_OPERATOR_TOKEN": "local-test-operator-credential"}
	env := func(k string) string { return values[k] }
	for _, bad := range []string{"short", values["FORGE_AGENT_TOKEN"], values["FORGE_OPERATOR_TOKEN"]} {
		values["FORGE_METRICS_TOKEN"] = bad
		if _, err := Load(env, false); err == nil {
			t.Fatal("unsafe metrics token")
		}
	}
	values["FORGE_METRICS_TOKEN"] = "dedicated-test-scrape-credential"
	if _, err := Load(env, false); err != nil {
		t.Fatal(err)
	}
}
