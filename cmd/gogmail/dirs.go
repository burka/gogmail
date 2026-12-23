package main

import (
	"fmt"
	"path/filepath"
)

// configDir is $XDG_CONFIG_HOME/gogmail, by default ~/.config/gogmail.
func configDir(getenv func(string) string) (string, error) {
	return xdgDir(getenv, "XDG_CONFIG_HOME", ".config", "config")
}

// credentialsPath is where auth keeps the authorization for poll.
func credentialsPath(getenv func(string) string) (string, error) {
	dir, err := configDir(getenv)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// stateDir is $XDG_STATE_HOME/gogmail, by default ~/.local/state/gogmail.
func stateDir(getenv func(string) string) (string, error) {
	return xdgDir(getenv, "XDG_STATE_HOME", filepath.Join(".local", "state"), "state")
}

func xdgDir(getenv func(string) string, variable, fallback, kind string) (string, error) {
	// The XDG specification says to ignore relative paths.
	if base := getenv(variable); filepath.IsAbs(base) {
		return filepath.Join(base, "gogmail"), nil
	}
	home := getenv("HOME")
	if home == "" {
		return "", fmt.Errorf("cannot locate the %s directory: set HOME or %s", kind, variable)
	}
	return filepath.Join(home, fallback, "gogmail"), nil
}
