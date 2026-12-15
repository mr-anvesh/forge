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
