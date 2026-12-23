package main

import "testing"

func TestDirectoriesFollowXDG(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		env           map[string]string
		config, state string // empty for an error
	}{
		{"default", map[string]string{"HOME": "/h"}, "/h/.config/gogmail", "/h/.local/state/gogmail"},
		{"xdg", map[string]string{"HOME": "/h", "XDG_CONFIG_HOME": "/c", "XDG_STATE_HOME": "/s"}, "/c/gogmail", "/s/gogmail"},
		{"relative xdg is ignored", map[string]string{"HOME": "/h", "XDG_CONFIG_HOME": "c", "XDG_STATE_HOME": "s"},
			"/h/.config/gogmail", "/h/.local/state/gogmail"},
		{"nothing set", nil, "", ""},
	}
	for _, tc := range tests {
		getenv := func(key string) string { return tc.env[key] }
		if got, err := configDir(getenv); got != tc.config || (err == nil) != (tc.config != "") {
			t.Errorf("%s: configDir = %q, %v; want %q", tc.name, got, err, tc.config)
		}
		if got, err := stateDir(getenv); got != tc.state || (err == nil) != (tc.state != "") {
			t.Errorf("%s: stateDir = %q, %v; want %q", tc.name, got, err, tc.state)
		}
	}
}
