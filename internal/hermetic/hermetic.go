// Package hermetic cuts a test binary off from the machine it runs on: no real
// home, config or state directory, no programs such as a browser opener, and no
// network beyond loopback.
package hermetic

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// DirPrefix names the throwaway directory that stands in for the real ones.
const DirPrefix = "gogmail-test-"

// Main runs the tests of a package, cut off; call it from TestMain.
func Main(m *testing.M) {
	dir, err := os.MkdirTemp("", DirPrefix)
	if err == nil {
		err = isolate(dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "isolate tests:", err)
		os.Exit(1)
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, "remove test directory:", err)
		code = 1
	}
	os.Exit(code)
}

func isolate(dir string) error {
	for variable, value := range map[string]string{
		"HOME":            dir,
		"XDG_CONFIG_HOME": filepath.Join(dir, "config"),
		"XDG_STATE_HOME":  filepath.Join(dir, "state"),
		"PATH":            dir,
	} {
		if err := os.Setenv(variable, value); err != nil {
			return err
		}
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return fmt.Errorf("unexpected default transport %T", http.DefaultTransport)
	}
	transport.Proxy = nil
	transport.DialContext = dialLoopback
	return nil
}

func dialLoopback(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("tests may not leave this machine: dial %s", address)
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}
