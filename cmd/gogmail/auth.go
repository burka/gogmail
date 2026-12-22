package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"

	"github.com/burka/gogmail/gmail"
)

func runAuth(ctx context.Context, args []string, d deps, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("gogmail auth", flag.ContinueOnError)
	flags.SetOutput(stderr)
	id := flags.String("client-id", "", "OAuth client ID (env GOGMAIL_CLIENT_ID)")
	secret := flags.String("client-secret", "", "OAuth client secret (env GOGMAIL_CLIENT_SECRET)")
	file := flags.String("client-secret-file", "", "client_secret.json downloaded from Google Cloud Console")
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	dir, err := gmail.ConfigDir(d.getenv)
	if err != nil {
		return err
	}
	opts := gmail.AuthOptions{ClientID: *id, ClientSecret: *secret, Transport: d.transport, OpenBrowser: d.openBrowser}
	if err := fillClient(&opts, *file, dir, d.getenv); err != nil {
		return err
	}
	cfg, err := gmail.RunAuthFlow(ctx, opts, stdout)
	if err != nil {
		return err
	}
	if err := gmail.SaveConfig(dir, cfg); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Authorized; saved in %s.\nNext: gogmail poll --label <name> --out <dir>\n", dir)
	return nil
}

// fillClient takes ID and secret together from the first source that has any:
// flags, --client-secret-file, environment, the previous authorization.
func fillClient(opts *gmail.AuthOptions, file, dir string, getenv func(string) string) error {
	if opts.ClientID != "" || opts.ClientSecret != "" {
		return nil
	}
	if file != "" {
		var err error
		opts.ClientID, opts.ClientSecret, err = gmail.ReadClientSecretFile(file)
		return err
	}
	opts.ClientID, opts.ClientSecret = getenv("GOGMAIL_CLIENT_ID"), getenv("GOGMAIL_CLIENT_SECRET")
	if opts.ClientID != "" || opts.ClientSecret != "" {
		return nil
	}
	saved, err := gmail.LoadConfig(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	opts.ClientID, opts.ClientSecret = saved.ClientID, saved.ClientSecret
	return nil
}
