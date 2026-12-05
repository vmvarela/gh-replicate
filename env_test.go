package main

import (
	"strings"
	"testing"
)

func envMap(t *testing.T, env []string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		if _, dup := m[k]; dup {
			t.Fatalf("duplicate env key %q", k)
		}
		m[k] = v
	}
	return m
}

func TestGitEnvBuildersKeepIsolation(t *testing.T) {
	base := []string{"GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_TERMINAL_PROMPT", "GIT_ATTR_NOSYSTEM", "LC_ALL"}
	for _, tc := range []struct {
		name string
		env  []string
		path bool
	}{
		{"local", localGitEnv(), true},
		{"aux", lfsAuxEnv("/tmp/root"), false},
		{"side", lfsSideEnv("/tmp/root", "tok", "/bin"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := envMap(t, tc.env)
			for _, k := range append(base, "HOME", "XDG_CONFIG_HOME") {
				if _, ok := m[k]; !ok {
					t.Errorf("missing %s", k)
				}
			}
			if _, ok := m["PATH"]; ok != tc.path {
				t.Errorf("PATH present = %v, want %v", ok, tc.path)
			}
		})
	}
	if got := envMap(t, lfsSideEnv("/tmp/root", "", ""))["GH_TOKEN"]; got != "" {
		t.Fatalf("GH_TOKEN set without a token: %q", got)
	}
	if got := envMap(t, lfsSideEnv("/tmp/root", "tok", ""))["GH_TOKEN"]; got != "tok" {
		t.Fatalf("GH_TOKEN = %q, want tok", got)
	}
}
